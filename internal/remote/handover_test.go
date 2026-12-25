package remote

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func liveHandoverFixture() LiveHandoverArgs {
	deadline := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
	return LiveHandoverArgs{
		Action: LiveHandoverPrepare, Deadline: &deadline,
		Key: LiveHandoverKey{
			Attempt: strings.Repeat("1", 32),
			Source: LiveHandoverSupervisor{
				Identity: Identity{Installation: "profile", Machine: "host"},
				Instance: "source",
				Artifact: RelayArtifact{Software: "lunar-relay/1.2.0", Build: strings.Repeat("a", 64)},
			},
			Target: RelayArtifact{Software: "lunar-relay/1.2.0", Build: strings.Repeat("b", 64)},
			Format: LiveHandoverFormatV1,
		},
	}
}

func assertHandoverError(t *testing.T, err error, code string) {
	t.Helper()
	if code == "" && err == nil {
		return
	}
	var e *Error
	if code == "" || !errors.As(err, &e) || e.Code != code || e.Outcome != NotApplied {
		t.Fatalf("got %v, want %q", err, code)
	}
}

func TestLiveHandoverCompatibility(t *testing.T) {
	key := liveHandoverFixture().Key
	for _, tc := range []struct {
		name, software, build string
		capable               bool
		source, target        LiveHandoverFormat
		code                  string
	}{
		{"same version different digest", key.Source.Artifact.Software, key.Source.Artifact.Build, true, key.Format, key.Format, ""},
		{"identical artifact", key.Target.Software, key.Target.Build, true, key.Format, key.Format, CodeHandoverSameBuild},
		{"newer release", "lunar-relay/1.3.0", key.Source.Artifact.Build, true, key.Format, key.Format, CodeHandoverNewer},
		{"unsupported capability", key.Source.Artifact.Software, "", false, "", key.Format, CodeUnsupportedOp},
		{"unknown build", key.Source.Artifact.Software, "", true, key.Format, key.Format, CodeHandoverIdentity},
		{"incompatible formats", key.Source.Artifact.Software, key.Source.Artifact.Build, true, key.Format, "relay-state.v2", CodeHandoverFormat},
		{"same unknown formats", key.Source.Artifact.Software, key.Source.Artifact.Build, true, "relay-state.v2", "relay-state.v2", CodeHandoverFormat},
		{"missing format", key.Source.Artifact.Software, key.Source.Artifact.Build, true, "", key.Format, CodeHandoverFormat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := RelayArtifact{Software: tc.software, Build: tc.build}
			assertHandoverError(t, CheckLiveHandoverCompatibility(tc.capable, source, key.Target, tc.source, tc.target), tc.code)
		})
	}
}

func TestLiveHandoverWire(t *testing.T) {
	args := liveHandoverFixture()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	wire := string(raw)
	for _, tc := range []struct {
		name string
		call Call
		code string
	}{
		{"prepare", Call{Op: OpLiveHandover, Args: raw}, ""},
		{"legacy op", Call{Op: OpHandover, Args: raw}, CodeInvalidArgs},
		{"operation id", Call{Op: OpLiveHandover, Operation: "op", Args: raw}, CodeInvalidArgs},
		{"run bound", Call{Op: OpLiveHandover, Run: &RunRef{Run: "run", Generation: 1}, Args: raw}, CodeInvalidArgs},
		{"null args", Call{Op: OpLiveHandover, Args: json.RawMessage("null")}, CodeInvalidArgs},
		{"trailing data", Call{Op: OpLiveHandover, Args: json.RawMessage(wire + "{}")}, CodeInvalidArgs},
		{"unknown target path", Call{Op: OpLiveHandover, Args: json.RawMessage(strings.Replace(wire, `"target":{`, `"target":{"path":"/bin/sh",`, 1))}, CodeInvalidArgs},
		{"bad release label", Call{Op: OpLiveHandover, Args: json.RawMessage(strings.Replace(wire, "lunar-relay/1.2.0", "lunar-relay/../1.2.0", 1))}, CodeInvalidArgs},
		{"bad attempt", Call{Op: OpLiveHandover, Args: json.RawMessage(strings.Replace(wire, args.Key.Attempt, "attempt-1", 1))}, CodeInvalidArgs},
		{"missing prepare deadline", Call{Op: OpLiveHandover, Args: json.RawMessage(strings.Replace(wire, `,"deadline":"2026-01-01T00:00:30Z"`, "", 1))}, CodeInvalidArgs},
		{"deadline on status", Call{Op: OpLiveHandover, Args: json.RawMessage(strings.Replace(wire, "prepare", "status", 1))}, CodeInvalidArgs},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseLiveHandover(tc.call)
			assertHandoverError(t, err, tc.code)
			if err == nil && (got.Key != args.Key || got.Action != args.Action || !got.Deadline.Equal(*args.Deadline)) {
				t.Fatalf("wire round trip = %+v", got)
			}
		})
	}

	var old Status
	if err := json.Unmarshal([]byte(`{"instance":"legacy","runs":[]}`), &old); err != nil || old.HandoverFormat != "" {
		t.Fatalf("legacy status = %+v, %v", old, err)
	}
	legacyWire, err := json.Marshal(old)
	if err != nil || strings.Contains(string(legacyWire), "handoverFormat") {
		t.Fatalf("legacy status wire = %s, %v", legacyWire, err)
	}
	var legacyReader struct {
		Instance string `json:"instance"`
	}
	if err := json.Unmarshal([]byte(`{"instance":"new","handoverFormat":"relay-state.v1","runs":[]}`), &legacyReader); err != nil || legacyReader.Instance != "new" {
		t.Fatalf("old reader = %+v, %v", legacyReader, err)
	}
}

func TestLiveHandoverReservation(t *testing.T) {
	prepare := liveHandoverFixture()
	deadline := *prepare.Deadline
	now := deadline.Add(-time.Second)
	r := LiveHandoverReservation{Key: prepare.Key, Deadline: deadline}
	release := LiveHandoverArgs{Action: LiveHandoverRelease, Key: prepare.Key}
	stale := release
	stale.Key.Attempt = strings.Repeat("2", 32)
	wrong := release
	wrong.Key.Source.Identity.Machine = "other"
	competing := stale
	competing.Action, competing.Deadline = LiveHandoverPrepare, prepare.Deadline
	assertHandoverError(t, prepare.Key.CheckSource(prepare.Key.Source), "")
	assertHandoverError(t, prepare.Key.CheckSource(wrong.Key.Source), CodeHandoverIdentity)
	assertHandoverError(t, prepare.CheckPreparationDeadline(now), "")
	assertHandoverError(t, prepare.CheckPreparationDeadline(deadline), CodeHandoverExpired)
	assertHandoverError(t, prepare.CheckPreparationDeadline(deadline.Add(-3*time.Minute)), CodeInvalidArgs)
	for _, tc := range []struct {
		name  string
		args  LiveHandoverArgs
		owner bool
		now   time.Time
		code  string
	}{
		{"prepare retry", prepare, true, now, ""},
		{"release", release, true, now, ""},
		{"expired release", release, true, deadline, CodeHandoverExpired},
		{"stale attempt", stale, true, now, CodeHandoverStale},
		{"wrong identity", wrong, true, now, CodeHandoverIdentity},
		{"competing prepare", competing, false, now, CodeBusy},
		{"competing release", release, false, now, CodeBusy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertHandoverError(t, r.CheckMutation(tc.args, tc.owner, tc.now), tc.code)
		})
	}
}

func TestLiveHandoverRecoveryConfirmation(t *testing.T) {
	args := liveHandoverFixture()
	holder := LiveHandoverSupervisor{Identity: args.Key.Source.Identity, Instance: "successor", Artifact: args.Key.Target}
	result := LiveHandoverResult{Key: args.Key, Phase: LiveHandoverRecovered, Deadline: *args.Deadline, Holder: &holder}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var decoded LiveHandoverResult
	if err := json.Unmarshal(raw, &decoded); err != nil || !decoded.ConfirmsRecovery(args.Key, holder) {
		t.Fatalf("recovered result = %+v, %v", decoded, err)
	}
	if decoded.ConfirmsRecovery(args.Key, args.Key.Source) {
		t.Fatal("accepted the original supervisor as the successor")
	}
	stale := args.Key
	stale.Attempt = strings.Repeat("2", 32)
	if decoded.ConfirmsRecovery(stale, holder) {
		t.Fatal("accepted recovery for a different attempt")
	}
	decoded.Phase = LiveHandoverReleased
	if decoded.ConfirmsRecovery(args.Key, holder) {
		t.Fatal("accepted release as recovery")
	}
	rollback := args.Key.Source
	rollback.Instance = "rollback"
	decoded.Phase, decoded.Holder = LiveHandoverRolledBack, &rollback
	if !decoded.ConfirmsRollback(args.Key, rollback) || decoded.ConfirmsRecovery(args.Key, rollback) {
		t.Fatal("rollback did not confirm the fresh source holder only")
	}
}
