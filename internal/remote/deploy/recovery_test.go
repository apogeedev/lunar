package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/apogeedev/lunar/internal/remote"
)

func TestConfirmLiveRecoveryOnReconnect(t *testing.T) {
	id := remote.Identity{Installation: "install", Machine: "machine"}
	for _, scenario := range []string{"lost-confirm", "newer-peer", "unhealthy", "rolled-back"} {
		t.Run(scenario, func(t *testing.T) {
			key := remote.LiveHandoverKey{
				Attempt: strings.Repeat("c", 32), Format: remote.LiveHandoverFormatV1,
				Source: remote.LiveHandoverSupervisor{Identity: id, Instance: "before",
					Artifact: remote.RelayArtifact{Software: "lunar-relay/2.0.0", Build: strings.Repeat("a", 64)}},
				Target: remote.RelayArtifact{Software: "lunar-relay/2.1.0", Build: strings.Repeat("b", 64)},
			}
			holder := remote.LiveHandoverSupervisor{Identity: id, Instance: "replacement", Artifact: key.Target}
			result := remote.LiveHandoverResult{Key: key, Phase: remote.LiveHandoverRecovered, Holder: &holder}
			if scenario == "rolled-back" {
				holder.Artifact, result.Phase = key.Source.Artifact, remote.LiveHandoverRolledBack
			}
			status := remote.Status{Instance: holder.Instance, Software: holder.Artifact.Software, Build: holder.Artifact.Build,
				HandoverFormat: key.Format, Storage: &remote.Storage{State: remote.StorageOK}}
			if scenario == "newer-peer" {
				status.Software = "lunar-relay/3.0.0"
			}
			if scenario == "unhealthy" {
				status.Storage.State = remote.StorageFailed
			}
			var resultMu sync.Mutex
			connect := func() *remote.Conn {
				t.Helper()
				client, server := net.Pipe()
				connected := make(chan error, 1)
				go func() {
					_, err := remote.Accept(t.Context(), server, remote.Config{Identity: id, Instance: status.Instance,
						Software: status.Software, Capabilities: []string{remote.CapabilityLiveHandover},
						Handler: remote.HandlerFunc(func(_ context.Context, call remote.Call) (remote.Reply, error) {
							switch call.Op {
							case remote.OpStatus:
								raw, err := json.Marshal(status)
								return remote.Reply{Result: raw}, err
							case remote.OpLiveHandover:
								args, err := remote.ParseLiveHandover(call)
								if err != nil || args.Key != key {
									return remote.Reply{}, errors.New("unexpected recovery key")
								}
								resultMu.Lock()
								defer resultMu.Unlock()
								if args.Action == remote.LiveHandoverConfirm {
									result.Acknowledged = true
									if scenario == "lost-confirm" {
										server.Close()
									}
								}
								raw, err := json.Marshal(result)
								return remote.Reply{Result: raw}, err
							}
							return remote.Reply{}, errors.New("unexpected operation")
						})})
					connected <- err
				}()
				conn, err := remote.Dial(t.Context(), client, remote.Config{Identity: id,
					Capabilities: []string{remote.CapabilityLiveHandover}})
				if err != nil {
					t.Fatal(err)
				}
				if err := <-connected; err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { conn.Close() })
				return conn
			}
			conn := connect()
			got, err := ConfirmLiveRecovery(t.Context(), conn, key)
			switch scenario {
			case "newer-peer", "unhealthy":
				if err == nil {
					t.Fatalf("confirmed unverified peer: %+v", got)
				}
			case "lost-confirm":
				if err == nil {
					t.Fatal("expected an ambiguous transport failure")
				}
				got, err := ConfirmLiveRecovery(t.Context(), connect(), key)
				if err != nil || !got.Acknowledged || !got.ConfirmsRecovery(key, holder) {
					t.Fatalf("did not observe the committed acknowledgement: %+v, %v", got, err)
				}
			case "rolled-back":
				if err != nil || !got.Acknowledged || !got.ConfirmsRollback(key, holder) {
					t.Fatalf("did not confirm the restored source: %+v, %v", got, err)
				}
			}
			s := Session{Conn: connect()}
			s.settleLive(t.Context(), key)
			want := UpgradeReady
			switch scenario {
			case "unhealthy", "newer-peer":
				want = UpgradeRecoveryRequired
			case "rolled-back":
				want = UpgradeRestored
			}
			if s.UpgradeState != want || s.UpgradePending != (want != UpgradeReady) {
				t.Fatalf("upgrade diagnostics: %+v, want %s", s, want)
			}
		})
	}
}

func TestLiveUpgradeRejectsIncompatibleState(t *testing.T) {
	id := remote.Identity{Installation: "install", Machine: "machine"}
	const software = "lunar-relay/2.0.0"
	client, server := net.Pipe()
	defer server.Close()
	accepted := make(chan error, 1)
	go func() {
		_, err := remote.Accept(t.Context(), server, remote.Config{Identity: id, Instance: "source", Software: software,
			Capabilities: []string{remote.CapabilityLiveHandover}, Handler: remote.HandlerFunc(func(context.Context, remote.Call) (remote.Reply, error) {
				t.Error("incompatible state sent a handover request")
				return remote.Reply{}, errors.New("unexpected request")
			})})
		accepted <- err
	}()
	conn, err := remote.Dial(t.Context(), client, remote.Config{Identity: id, Capabilities: []string{remote.CapabilityLiveHandover}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := <-accepted; err != nil {
		t.Fatal(err)
	}
	s := Session{Conn: conn, Version: "2.0.0", SHA256: strings.Repeat("b", 64), Status: remote.Status{
		Instance: "source", Software: software, Build: strings.Repeat("a", 64), HandoverFormat: "relay-state.future",
	}}
	err = s.replaceLive(t.Context(), func(Stage) { t.Error("entered update progress") }, func() error {
		return errors.New("attempted to reattach")
	}, false)
	if err != nil || s.UpgradeState != UpgradeDeferred || s.UpgradeReason != UpgradeIncompatible ||
		!s.UpgradePending || s.Conn != conn || conn.Err() != nil {
		t.Fatalf("incompatible relay was not preserved: %+v, %v", s, err)
	}
}

func TestLiveUpgradeRetriesOnlyOnExplicitRefresh(t *testing.T) {
	id := remote.Identity{Installation: "install", Machine: "machine"}
	const software = "lunar-relay/2.0.0"
	source := remote.RelayArtifact{Software: software, Build: strings.Repeat("a", 64)}
	target := remote.RelayArtifact{Software: software, Build: strings.Repeat("b", 64)}
	for _, manual := range []bool{false, true} {
		name := "automatic"
		want := UpgradeRestored
		if manual {
			name, want = "explicit", UpgradeDeferred
		}
		t.Run(name, func(t *testing.T) {
			client, server := net.Pipe()
			defer server.Close()
			accepted := make(chan error, 1)
			var actions []remote.LiveHandoverAction
			var mu sync.Mutex
			go func() {
				_, err := remote.Accept(t.Context(), server, remote.Config{Identity: id, Instance: "source", Software: software,
					Capabilities: []string{remote.CapabilityLiveHandover}, Handler: remote.HandlerFunc(func(_ context.Context, call remote.Call) (remote.Reply, error) {
						args, err := remote.ParseLiveHandover(call)
						if err != nil {
							return remote.Reply{}, err
						}
						mu.Lock()
						defer mu.Unlock()
						actions = append(actions, args.Action)
						if args.Key.Source != (remote.LiveHandoverSupervisor{Identity: id, Instance: "source", Artifact: source}) || args.Key.Target != target {
							return remote.Reply{}, errors.New("incorrect handover binding")
						}
						result := remote.LiveHandoverResult{Key: args.Key}
						switch args.Action {
						case remote.LiveHandoverPrepare:
							if args.RetryFailed != manual {
								return remote.Reply{}, errors.New("incorrect retry flag")
							}
							if !manual {
								return remote.Reply{}, remote.Errorf(remote.CodeHandoverRetry, remote.NotApplied, "explicit retry required")
							}
							result.Phase = remote.LiveHandoverPrepared
						case remote.LiveHandoverRelease:
							return remote.Reply{}, remote.Errorf(remote.CodeBusy, remote.NotApplied, "controller attached")
						case remote.LiveHandoverCancel:
							result.Phase = remote.LiveHandoverCancelled
						}
						raw, err := json.Marshal(result)
						return remote.Reply{Result: raw}, err
					})})
				accepted <- err
			}()
			conn, err := remote.Dial(t.Context(), client, remote.Config{Identity: id, Capabilities: []string{remote.CapabilityLiveHandover}})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := <-accepted; err != nil {
				t.Fatal(err)
			}
			s := &Session{Conn: conn, Version: "2.0.0", SHA256: target.Build, Status: remote.Status{
				Instance: "source", Software: software, Build: source.Build, HandoverFormat: remote.LiveHandoverFormatV1,
			}}
			err = s.replaceLive(t.Context(), func(Stage) {}, func() error {
				return errors.New("an explicit refusal should keep the source connection")
			}, manual)
			if err != nil || s.UpgradeState != want || s.Conn.Err() != nil {
				t.Fatalf("upgrade state: %s, want %s, error: %v", s.UpgradeState, want, err)
			}
			wantActions := []remote.LiveHandoverAction{remote.LiveHandoverPrepare}
			if manual {
				wantActions = append(wantActions, remote.LiveHandoverRelease, remote.LiveHandoverCancel)
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(actions, wantActions) {
				t.Fatalf("actions: %v, want %v", actions, wantActions)
			}
		})
	}
}
