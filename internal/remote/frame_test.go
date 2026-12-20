package remote

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestFramesSurviveSplitReads(t *testing.T) {
	var buf bytes.Buffer
	w := NewFrameWriter(&buf, MinFrameLimit)
	bodies := []string{`{"type":"hello"}`, strings.Repeat("x", 5000), "y"}
	if err := WritePreface(&buf); err != nil {
		t.Fatal(err)
	}
	for _, b := range bodies {
		if err := w.Write([]byte(b)); err != nil {
			t.Fatal(err)
		}
	}
	for name, r := range map[string]func(io.Reader) io.Reader{
		"one byte": iotest.OneByteReader,
		"half":     iotest.HalfReader,
		"whole":    func(r io.Reader) io.Reader { return r },
	} {
		t.Run(name, func(t *testing.T) {
			fr := NewFrameReader(r(bytes.NewReader(buf.Bytes())), MinFrameLimit)
			if err := fr.ReadPreface(); err != nil {
				t.Fatal(err)
			}
			for _, want := range bodies {
				got, err := fr.Read()
				if err != nil || string(got) != want {
					t.Fatalf("Read = %.20q, %v; want %.20q", got, err, want)
				}
			}
			if _, err := fr.Read(); err != io.EOF {
				t.Fatalf("after the last frame: %v, want io.EOF", err)
			}
		})
	}
}

func TestFrameLimits(t *testing.T) {
	w := NewFrameWriter(io.Discard, MinFrameLimit)
	if err := w.Write(make([]byte, MinFrameLimit+1)); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("oversize write: %v", err)
	}
	if err := w.Write(nil); !errors.Is(err, ErrMalformed) {
		t.Fatalf("empty write: %v", err)
	}

	// A header announcing an oversize frame is refused before the body is
	// read, so a body that never comes does not hold the reader.
	var head [4]byte
	binary.BigEndian.PutUint32(head[:], 1<<31)
	_, err := NewFrameReader(bytes.NewReader(head[:]), MinFrameLimit).Read()
	if !errors.Is(err, ErrFrameTooLarge) || !errors.Is(err, ErrMalformed) {
		t.Fatalf("oversize header: %v", err)
	}
	binary.BigEndian.PutUint32(head[:], 0)
	if _, err := NewFrameReader(bytes.NewReader(head[:]), MinFrameLimit).Read(); !errors.Is(err, ErrMalformed) {
		t.Fatalf("empty frame: %v", err)
	}
	binary.BigEndian.PutUint32(head[:], 10)
	if _, err := NewFrameReader(bytes.NewReader(append(head[:], "abc"...)), MinFrameLimit).Read(); !errors.Is(err, ErrTransport) {
		t.Fatalf("truncated body: %v", err)
	}
	if _, err := NewFrameReader(bytes.NewReader(head[:2]), MinFrameLimit).Read(); !errors.Is(err, ErrTransport) {
		t.Fatalf("truncated header: %v", err)
	}
}

func TestPreface(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		want     error
	}{
		{"ours", Preface + "rest", nil},
		{"login banner", "Last login: Sun Dec 20 from 192.0.2.1\n" + Preface, ErrMalformed},
		{"other framing", "lunar-relay-frames/2\n", ErrUnsupportedVersion},
		{"truncated", Preface[:5], ErrTransport},
		{"empty", "", ErrTransport},
		{"short garbage", "hi", ErrMalformed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ReadPreface(strings.NewReader(tc.in))
			if tc.want == nil && err != nil || tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("ReadPreface(%q) = %v, want %v", tc.in, err, tc.want)
			}
		})
	}
}

func TestValidID(t *testing.T) {
	for _, ok := range []string{"a", "0f3c9a", "_x", "inst_1-x_y", "123", strings.Repeat("a", MaxIDLen)} {
		if err := ValidID(ok); err != nil {
			t.Errorf("ValidID(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"", "-rf", ".hidden", "run:alpha", "run.alpha", "a:", "a.", "a b", "a;b", "a/b", "$(x)", "é", "a\n", strings.Repeat("a", MaxIDLen+1)} {
		if err := ValidID(bad); err == nil {
			t.Errorf("ValidID(%q) accepted", bad)
		}
	}
}

func TestLaunchIdentityValidate(t *testing.T) {
	good := LaunchIdentity{Identity: testID, RunRef: RunRef{Run: "r1", Generation: 1}, Operation: "op-1"}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*LaunchIdentity){
		"no installation": func(l *LaunchIdentity) { l.Installation = "" },
		"no machine":      func(l *LaunchIdentity) { l.Machine = "" },
		"no run":          func(l *LaunchIdentity) { l.Run = "" },
		"generation 0":    func(l *LaunchIdentity) { l.Generation = 0 },
		"bad operation":   func(l *LaunchIdentity) { l.Operation = "a b" },
	} {
		l := good
		mut(&l)
		if l.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
