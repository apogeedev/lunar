package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/apogeedev/lunar/internal/relayassets"
	"github.com/apogeedev/lunar/internal/remote"
)

// VerifyLiveArtifacts checks both immutable installed artifacts before a drain.
// The attempt already binds the source digest to the running executable.
func VerifyLiveArtifacts(ctx context.Context, home string, uid int, key remote.LiveHandoverKey) error {
	for _, artifact := range []remote.RelayArtifact{key.Source.Artifact, key.Target} {
		if _, err := VerifyLiveArtifact(ctx, home, uid, artifact, key.Format); err != nil {
			return fmt.Errorf("verify relay %s (%s): %w", artifact.Software, artifact.Build, err)
		}
	}
	return nil
}

// VerifyLiveArtifact resolves an artifact by its release and digest and checks
// the published executable. Home comes from the validated local account.
// The install store keeps both builds, including the executable paths already
// embedded in live workers' bdd shims.
func VerifyLiveArtifact(ctx context.Context, home string, uid int, artifact remote.RelayArtifact, format remote.LiveHandoverFormat) (string, error) {
	if !artifact.Valid() || !format.CompatibleWith(remote.LiveHandoverFormatV1) || runtime.GOOS != "linux" {
		return "", errors.New("unknown relay artifact, platform or state format")
	}
	ctx, cancel := context.WithTimeout(ctx, DefaultStartTimeout)
	defer cancel()
	version := strings.TrimPrefix(artifact.Software, remote.RelaySoftwarePrefix)
	root := filepath.Join(home, ".local", "share", "lunar-relay")
	dir := filepath.Join(root, version+"-"+artifact.Build)
	for _, path := range []string{root, dir} {
		if err := privateDir(path, uid); err != nil {
			return "", err
		}
	}
	path := filepath.Join(dir, "lunar-relay")
	f, err := openPrivateFile(path, os.O_RDONLY, uid)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	if fi.Mode().Perm() != 0o500 {
		return "", errors.New("installed relay must have mode 0500")
	}
	if err := relayassets.CheckExecutable(f, fi.Size(), runtime.GOARCH); err != nil {
		return "", err
	}
	hash := sha256.New()
	size, err := io.Copy(hash, io.LimitReader(f, fi.Size()+1))
	if err != nil {
		return "", err
	}
	if size != fi.Size() || hex.EncodeToString(hash.Sum(nil)) != artifact.Build {
		return "", errors.New("installed relay digest does not match")
	}
	// Execute the exact verified file for metadata, even if its directory
	// entry changes while the verification is in progress.
	cmd := exec.CommandContext(ctx, "/proc/self/fd/3", "version")
	cmd.ExtraFiles = []*os.File{f}
	raw, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("read verified relay version: %w", err)
	}
	var info struct {
		Name           string
		Version        string
		OS             string
		Arch           string
		Protocol       relayassets.Protocol
		HandoverFormat remote.LiveHandoverFormat
		LiveHandover   bool
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		return "", fmt.Errorf("read verified relay metadata: %w", err)
	}
	if info.Name != "lunar-relay" || info.Version != version || info.OS != "linux" || info.Arch != runtime.GOARCH ||
		info.Protocol.Min < 1 || info.Protocol.Min > info.Protocol.Max ||
		info.Protocol.Min > remote.MaxProtocol || info.Protocol.Max < remote.MinProtocol ||
		!info.LiveHandover || !info.HandoverFormat.CompatibleWith(format) {
		return "", errors.New("installed relay version, architecture, protocol or state format is incompatible")
	}
	current, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !os.SameFile(fi, current) {
		return "", errors.New("installed relay changed during verification")
	}
	return path, nil
}
