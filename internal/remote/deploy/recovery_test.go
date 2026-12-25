package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"net"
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
		})
	}
}
