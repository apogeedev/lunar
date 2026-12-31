package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/relayfixture"
	"github.com/apogeedev/lunar/internal/remote"
)

func TestLiveRecoveryWithoutSource(t *testing.T) {
	for _, fault := range []string{"prepared", "missing-journal", "incompatible", "exhausted", "restart-ready"} {
		t.Run(fault, func(t *testing.T) {
			ctx := t.Context()
			l := layout(t, idA, home(t))
			opts := liveTestOptions(l)
			opts.LiveWork = func() bool { return false }
			opts.Adapters = relayfixture.Adapters(l.Runs)
			opts.LiveHandover = &LiveHandoverOptions{VerifyRecovery: verifyFixtureRecovery}
			source, err := Start(opts)
			must(t, err)
			must(t, source.agents.ready())
			args := liveTestArgs(source, 10, time.Second)
			j, err := source.Journal()
			must(t, err)
			state, err := liveState(ctx, l, true)
			must(t, err)
			must(t, markLiveRecovery(l))
			record := remote.LiveHandoverResult{Key: args.Key, Deadline: *args.Deadline, Phase: remote.LiveHandoverPrepared, State: state}
			must(t, j.PrepareHandover(ctx, record))
			if fault != "prepared" {
				after := record
				after.Phase = remote.LiveHandoverStartingTarget
				if fault == "restart-ready" {
					after.Phase = remote.LiveHandoverReleased
				}
				must(t, j.ChangeHandover(ctx, record, after))
				record = after
			}
			// The durable record remains after the original process is gone.
			stop, cancel := context.WithCancel(ctx)
			cancel()
			must(t, source.Run(stop))
			if fault == "missing-journal" {
				must(t, os.Rename(l.Journal, l.Journal+".held"))
				spawns := 0
				_, err := Connect(ctx, l, func(context.Context) error {
					spawns++
					_, err := Start(opts)
					return err
				})
				if !errors.Is(err, ErrRecoveryRequired) || spawns != 1 {
					t.Fatalf("unreadable journal attach: %v (spawns %d)", err, spawns)
				}
				if _, err := os.Stat(l.Journal); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("startup recreated the missing journal: %v", err)
				}
				if err := Uninstall(ctx, l); !errors.Is(err, ErrUninstallBusy) {
					t.Fatalf("uninstall with missing recovery journal: %v", err)
				}
				return
			}
			if fault == "incompatible" {
				dsn := url.URL{Scheme: "file", Path: filepath.Join(l.Runs, "db.sqlite"), RawQuery: "mode=rw"}
				db, err := sql.Open("sqlite", dsn.String())
				must(t, err)
				defer db.Close()
				_, err = db.ExecContext(ctx, "PRAGMA user_version = 42")
				must(t, err)
				defer func() {
					var version int
					must(t, db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version))
					if version != 42 {
						t.Fatalf("recovery rewrote the store version: %d", version)
					}
				}()
			}
			if fault == "exhausted" {
				opts.LiveHandover.VerifyRecovery = func(context.Context, remote.RelayArtifact, remote.LiveHandoverFormat) error {
					return errors.New("source executable digest changed")
				}
			}
			observed, err := InspectLiveRecovery(ctx, l)
			must(t, err)
			if observed.Key != record.Key || observed.Phase != record.Phase {
				t.Fatalf("wrong recovered reservation: %+v", observed)
			}
			if fault == "restart-ready" {
				opts.Build = func() string { return record.Key.Target.Build }
				runAndStop := func() string {
					t.Helper()
					s, err := ResumeLive(ctx, opts, record.Key)
					must(t, err)
					stop, cancel := context.WithCancel(ctx)
					cancel()
					must(t, s.Run(stop))
					return s.Instance()
				}
				first := runAndStop()
				ready, err := InspectLiveRecovery(ctx, l)
				must(t, err)
				if ready.Holder == nil || ready.Holder.Instance != first || !ready.ConfirmsRecovery(record.Key, *ready.Holder) {
					t.Fatalf("expected to find the original ready instance: %+v", ready)
				}
				if ready.State != record.State {
					t.Fatalf("recovery without migration changed state: %q -> %q", record.State, ready.State)
				}
				second := runAndStop()
				ready, err = InspectLiveRecovery(ctx, l)
				must(t, err)
				if first == second || !ready.Restarted || ready.Holder == nil || ready.Holder.Instance != second {
					t.Fatalf("expected one exact-build restart: %+v", ready)
				}
				if _, err := ResumeLive(ctx, opts, record.Key); !errors.Is(err, ErrRecoveryRequired) {
					t.Fatalf("exhausted restart was retried: %v", err)
				}
				return
			}
			replacement, err := ResumeLive(ctx, opts, record.Key)
			if fault != "prepared" {
				if !errors.Is(err, ErrRecoveryRequired) {
					t.Fatalf("unsafe recovery: %v", err)
				}
				observed, err = InspectLiveRecovery(ctx, l)
				must(t, err)
				if fault == "incompatible" && observed.Phase != remote.LiveHandoverRecoveryRequired {
					t.Fatalf("incompatible store did not block recovery: %+v", observed)
				}
				if _, err := RecoveryArtifact(observed); !errors.Is(err, ErrRecoveryRequired) {
					t.Fatalf("unsafe attempt offered another startup: %+v %v", observed, err)
				}
				if _, err := ResumeLive(ctx, opts, record.Key); !errors.Is(err, ErrRecoveryRequired) {
					t.Fatalf("unsafe attempt could be retried: %v", err)
				}
				return
			}
			must(t, err)
			stop, cancel = context.WithCancel(ctx)
			defer func() {
				cancel()
				must(t, replacement.Run(stop))
			}()
			j, err = replacement.Journal()
			must(t, err)
			result, err := j.Handover(ctx, record.Key.Attempt)
			must(t, err)
			if result.Holder == nil || !result.ConfirmsRollback(record.Key, *result.Holder) || replacement.Instance() == source.Instance() {
				t.Fatalf("prepared attempt did not restore a fresh source: %+v", result)
			}
		})
	}
}

func liveTestStore(t *testing.T, path string) *sql.DB {
	t.Helper()
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "mode=rw&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", dsn.String())
	must(t, err)
	t.Cleanup(func() { db.Close() })
	return db
}

func TestLiveRecoveryMigratesStores(t *testing.T) {
	for _, store := range []string{"runs-2.0.2", "journal"} {
		t.Run(store, func(t *testing.T) {
			ctx := t.Context()
			l := layout(t, idA, home(t))
			opts := liveTestOptions(l)
			opts.Adapters = relayfixture.Adapters(l.Runs)
			opts.LiveHandover = &LiveHandoverOptions{VerifyRecovery: verifyFixtureRecovery}
			source, err := Start(opts)
			must(t, err)
			must(t, source.agents.ready())
			args := liveTestArgs(source, 10, time.Second)
			stop, cancel := context.WithCancel(ctx)
			cancel()
			must(t, source.Run(stop))

			var db *sql.DB
			var restored string
			if store == "runs-2.0.2" {
				db = liveTestStore(t, filepath.Join(l.Runs, "db.sqlite"))
				_, err = db.ExecContext(ctx, `DROP INDEX runs_one_interruption;
					ALTER TABLE runs DROP COLUMN interrupted;
					ALTER TABLE runs DROP COLUMN recovery`)
				restored = `SELECT (SELECT COUNT(*) FROM pragma_table_info('runs') WHERE name IN ('interrupted', 'recovery')) = 2
					AND EXISTS (SELECT 1 FROM sqlite_schema WHERE type = 'index' AND name = 'runs_one_interruption')`
			} else {
				db = liveTestStore(t, l.Journal)
				_, err = db.ExecContext(ctx, "DROP TABLE board_notes")
				restored = "SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'board_notes')"
			}
			must(t, err)
			state, err := liveState(ctx, l, true)
			must(t, err)
			must(t, markLiveRecovery(l))
			j, err := openRecoveryJournal(ctx, l, opts.Journal)
			must(t, err)
			record := remote.LiveHandoverResult{Key: args.Key, Deadline: *args.Deadline, Phase: remote.LiveHandoverReleased, State: state}
			err = j.PrepareHandover(ctx, record)
			must(t, j.Close())
			must(t, err)

			opts.Build = func() string { return record.Key.Target.Build }
			target, err := ResumeLive(ctx, opts, record.Key)
			must(t, err)
			stop, cancel = context.WithCancel(ctx)
			cancel()
			must(t, target.Run(stop))
			result, err := InspectLiveRecovery(ctx, l)
			must(t, err)
			if result.Holder == nil || result.Holder.Instance != target.Instance() || !result.ConfirmsRecovery(record.Key, *result.Holder) {
				t.Fatalf("expected recovered target: %+v", result)
			}
			var haveSchema bool
			must(t, db.QueryRowContext(ctx, restored).Scan(&haveSchema))
			if !haveSchema {
				t.Fatal("target did not restore the missing schema")
			}
			current, err := liveState(ctx, l, true)
			must(t, err)
			if result.State != current || result.State == state {
				t.Fatalf("recovered state %q, expected migrated state %q to replace %q", result.State, current, state)
			}
		})
	}
}

func TestLivePreflightAndReleaseRefusalKeepSource(t *testing.T) {
	l := layout(t, idA, home(t))
	opts := liveTestOptions(l)
	opts.LiveHandover = &LiveHandoverOptions{StartTarget: func(context.Context, remote.LiveHandoverKey, *os.File) error {
		t.Error("a failed verification reached target startup")
		return errors.New("unexpected startup")
	}}
	s, _ := running(t, opts)
	conn, err := dialSupervisor(l.Socket, l.UID)
	must(t, err)
	controller, err := remote.Dial(t.Context(), conn, remote.Config{Identity: l.Identity})
	must(t, err)
	defer controller.Close()
	c := liveTestSession(t, s)
	attempt := liveTestArgs(s, 11, 10*time.Second)
	badArtifact := errors.New("simulated artifact verification failure")
	check := func(context.Context, remote.LiveHandoverKey) error { return badArtifact }
	if _, err := c.prepareLive(t.Context(), attempt, check); !errors.Is(err, badArtifact) {
		t.Fatalf("bad preflight: %v", err)
	}
	if _, err := os.Stat(recoveryMarker(l)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bad preflight reserved the namespace: %v", err)
	}
	reply, err := liveTestCall(c, t.Context(), attempt)
	liveTestPhase(t, attempt, reply, err, remote.LiveHandoverPrepared)
	if _, err := c.releaseLive(t.Context(), liveTestAction(attempt, remote.LiveHandoverRelease), check); !errors.Is(err, badArtifact) {
		t.Fatalf("bad release preflight: %v", err)
	}
	dsn := url.URL{Scheme: "file", Path: l.Journal, RawQuery: "mode=rw"}
	db, err := sql.Open("sqlite", dsn.String())
	must(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(), `CREATE TRIGGER fail_release BEFORE UPDATE ON live_handover
		WHEN json_extract(CAST(NEW.result AS TEXT), '$.phase') = 'released'
		BEGIN SELECT RAISE(ABORT, 'fixture release write failure'); END`)
	must(t, err)
	_, err = liveTestCall(c, t.Context(), liveTestAction(attempt, remote.LiveHandoverRelease))
	refused(t, err, remote.CodeStorage, remote.NotApplied)
	reply, err = liveTestCall(c, t.Context(), liveTestAction(attempt, remote.LiveHandoverStatus))
	liveTestPhase(t, attempt, reply, err, remote.LiveHandoverPrepared)
	reply, err = liveTestCall(c, t.Context(), liveTestAction(attempt, remote.LiveHandoverCancel))
	liveTestPhase(t, attempt, reply, err, remote.LiveHandoverCancelled)
	resp, err := controller.Call(t.Context(), remote.Call{Op: remote.OpStatus})
	must(t, err)
	if !strings.Contains(string(resp.Result), s.Instance()) {
		t.Fatalf("original supervisor did not resume: %s", resp.Result)
	}
}

// The Linux fixture supplies the actual cross-built executable so the
// verifier exercises ELF headers and the subprocess version query together.
func TestVerifyLiveArtifact(t *testing.T) {
	binary := os.Getenv("LUNAR_RELAY_VERIFIER_TEST_BINARY")
	if binary == "" {
		t.Skip("requires an installed-artifact test binary built for this Linux architecture")
	}
	raw, err := os.ReadFile(binary)
	must(t, err)
	digest := fmt.Sprintf("%x", sha256.Sum256(raw))
	h := home(t)
	stage := func(version string) (remote.RelayArtifact, string) {
		t.Helper()
		dir := filepath.Join(h, ".local", "share", "lunar-relay", version+"-"+digest)
		must(t, os.MkdirAll(dir, 0o700))
		path := filepath.Join(dir, "lunar-relay")
		must(t, os.WriteFile(path, raw, 0o500))
		return remote.RelayArtifact{Software: remote.RelaySoftwarePrefix + version, Build: digest}, path
	}
	artifact, path := stage("dev")
	got, err := VerifyLiveArtifact(t.Context(), h, os.Getuid(), artifact, remote.LiveHandoverFormatV1)
	must(t, err)
	if got != path {
		t.Fatalf("verified path %q, expected %q", got, path)
	}
	wrongRelease, _ := stage("9.9.9")
	if _, err := VerifyLiveArtifact(t.Context(), h, os.Getuid(), wrongRelease, remote.LiveHandoverFormatV1); err == nil ||
		!strings.Contains(err.Error(), "version, architecture, protocol or state format") {
		t.Fatalf("wrong release metadata: %v", err)
	}
	must(t, os.Chmod(path, 0o700))
	must(t, os.WriteFile(path, append(raw, 0), 0o700))
	must(t, os.Chmod(path, 0o500))
	if _, err := VerifyLiveArtifact(t.Context(), h, os.Getuid(), artifact, remote.LiveHandoverFormatV1); err == nil ||
		!strings.Contains(err.Error(), "digest does not match") {
		t.Fatalf("changed executable: %v", err)
	}
}
