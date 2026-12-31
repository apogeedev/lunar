package board

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

// PermissionMode is the one global approval mode for new agent sessions.
type PermissionMode string

const (
	ModeAuto PermissionMode = "auto" // the default
	ModeYOLO PermissionMode = "yolo"
)

// DataFolder is the folder ID by which PrepareLaunch knows the data root. It is
// not registered, so Settings does not list it.
const DataFolder int64 = -1

const permissionModeKey = "permission_mode"

var (
	ErrFolderNotFound    = errors.New("folder is not registered")
	ErrFolderUnavailable = errors.New("folder is missing or inaccessible")
)

// Folder is a registered local directory. Registering and removing one never
// touches the directory itself.
type Folder struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Path string `json:"path"` // canonical: absolute with symlinks resolved
	// Available reports whether the path could be launched in when read.
	Available bool `json:"available"`
}

// Settings is the stored launch configuration.
type Settings struct {
	// Instance is a random identity of this data root, so that what a browser
	// keeps for one is never applied to another served at the same address.
	Instance       string         `json:"instance"`
	PermissionMode PermissionMode `json:"permissionMode"`
	Folders        []Folder       `json:"folders"`
	Summarization  Summarization  `json:"summarization"`
}

// Launch is what a new session starts with. It is a snapshot: later changes to
// the settings apply to later launches only.
type Launch struct {
	Dir            string
	PermissionMode PermissionMode
}

// canonicalDir resolves path to a directory that can be listed and entered.
func canonicalDir(path string) (string, os.FileInfo, error) {
	fail := func(err error) (string, os.FileInfo, error) {
		return "", nil, fmt.Errorf("folder %q: %w: %w", path, ErrFolderUnavailable, err)
	}
	if !filepath.IsAbs(path) || !utf8.ValidString(path) {
		return fail(ErrInvalid)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fail(err)
	}
	// Checked before opening, which would block on a named pipe.
	info, err := os.Stat(resolved)
	if err != nil {
		return fail(err)
	}
	if !info.IsDir() {
		return fail(errors.New("not a directory"))
	}
	// Looking up "." needs search permission, as a working directory does.
	if _, err := os.Stat(resolved + string(filepath.Separator) + "."); err != nil {
		return fail(err)
	}
	dir, err := os.Open(resolved)
	if err != nil {
		return fail(err)
	}
	defer dir.Close()
	if _, err := dir.Readdirnames(1); err != nil && !errors.Is(err, io.EOF) {
		return fail(err)
	}
	return resolved, info, nil
}

// stillCanonical reports whether a stored path still names a usable directory
// itself, rather than having since become a link to another one.
func stillCanonical(path string) (os.FileInfo, bool) {
	resolved, info, err := canonicalDir(path)
	return info, err == nil && resolved == path
}

func folderAt(id int64, path string) Folder {
	_, ok := stillCanonical(path)
	return Folder{ID: id, Name: filepath.Base(path), Path: path, Available: ok}
}

func (c catalog) folders(ctx context.Context) ([]Folder, error) {
	rows, err := c.tx.QueryContext(ctx, `SELECT id, path FROM folders ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("read folders: %w", err)
	}
	defer rows.Close()
	folders := []Folder{}
	for rows.Next() {
		var id int64
		var path string
		if err := rows.Scan(&id, &path); err != nil {
			return nil, fmt.Errorf("read folders: %w", err)
		}
		folders = append(folders, folderAt(id, path))
	}
	return folders, rows.Err()
}

// permissionMode reads the global mode. Anything but a stored YOLO is Auto.
func (c catalog) permissionMode(ctx context.Context) (PermissionMode, error) {
	var value string
	err := c.tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, permissionModeKey).Scan(&value)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("read permission mode: %w", err)
	}
	if PermissionMode(value) == ModeYOLO {
		return ModeYOLO, nil
	}
	return ModeAuto, nil
}

// Settings reads the profile settings and registered folders, oldest first.
func (s *Store) Settings(ctx context.Context) (Settings, error) {
	var out Settings
	err := s.locked(ctx, func(c catalog) (err error) {
		if out.Summarization, err = c.summarization(ctx); err != nil {
			return err
		}
		if out.PermissionMode, err = c.permissionMode(ctx); err != nil {
			return err
		}
		if out.Folders, err = c.folders(ctx); err != nil {
			return err
		}
		return c.tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'instance'`).Scan(&out.Instance)
	})
	return out, err
}

// SetPermissionMode stores the global mode.
func (s *Store) SetPermissionMode(ctx context.Context, mode PermissionMode) error {
	if mode != ModeAuto && mode != ModeYOLO {
		return fmt.Errorf("permission mode %q: %w", mode, ErrInvalid)
	}
	return s.locked(ctx, func(c catalog) error {
		_, err := c.tx.ExecContext(ctx,
			`INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			permissionModeKey, string(mode))
		return err
	})
}

// AddFolder registers an existing directory. A directory already registered
// under any alias of its path is returned as it is.
func (s *Store) AddFolder(ctx context.Context, path string) (Folder, error) {
	resolved, info, err := canonicalDir(path)
	if err != nil {
		return Folder{}, err
	}
	var folder Folder
	err = s.locked(ctx, func(c catalog) error {
		folders, err := c.folders(ctx)
		if err != nil {
			return err
		}
		for _, known := range folders {
			// SameFile also catches spellings that differ in case on a
			// case-insensitive volume.
			if other, ok := stillCanonical(known.Path); known.Path == resolved || ok && os.SameFile(info, other) {
				folder = known
				return nil
			}
		}
		result, err := c.tx.ExecContext(ctx, `INSERT INTO folders (path) VALUES (?)`, resolved)
		if err != nil {
			return err
		}
		id, err := result.LastInsertId()
		folder = folderAt(id, resolved)
		return err
	})
	if err != nil {
		return Folder{}, err
	}
	return folder, nil
}

// RemoveFolder forgets a registration. Removing one already gone succeeds.
func (s *Store) RemoveFolder(ctx context.Context, id int64) error {
	return s.locked(ctx, func(c catalog) error {
		_, err := c.tx.ExecContext(ctx, `DELETE FROM folders WHERE id = ?`, id)
		return err
	})
}

// PrepareLaunch revalidates a registered folder, or DataFolder, and snapshots the permission
// mode. Every launch must take its working directory and mode from here.
func (s *Store) PrepareLaunch(ctx context.Context, folderID int64) (Launch, error) {
	var launch Launch
	err := s.locked(ctx, func(c catalog) error {
		var err error
		if folderID == DataFolder {
			if launch.Dir, _, err = canonicalDir(s.root); err != nil {
				return err
			}
			launch.PermissionMode, err = c.permissionMode(ctx)
			return err
		}
		err = c.tx.QueryRowContext(ctx, `SELECT path FROM folders WHERE id = ?`, folderID).Scan(&launch.Dir)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("folder %d: %w", folderID, ErrFolderNotFound)
		}
		if err != nil {
			return err
		}
		if _, ok := stillCanonical(launch.Dir); !ok {
			return fmt.Errorf("folder %q: %w", launch.Dir, ErrFolderUnavailable)
		}
		launch.PermissionMode, err = c.permissionMode(ctx)
		return err
	})
	if err != nil {
		return Launch{}, err
	}
	return launch, nil
}

// Summarization chooses a backend independently for each source runtime.
type Summarization struct {
	Codex         string `json:"codex"`
	Claude        string `json:"claude"`
	OpenCode      string `json:"opencode"`
	OpenCodeModel string `json:"openCodeModel"`
}

// SummaryTarget is the effective choice. Its zero value disables generation.
type SummaryTarget struct {
	Backend string
	Model   string
}

// SummaryRuntimes lists the source runtimes with a user-configurable choice.
func SummaryRuntimes() []string { return []string{"codex", "claude", "opencode"} }

func (s Summarization) Target(runtime string) SummaryTarget {
	var choice string
	switch runtime {
	case "codex":
		choice = s.Codex
	case "claude":
		choice = s.Claude
	case "opencode":
		choice = s.OpenCode
	}
	switch choice {
	case "claude", "codex":
		return SummaryTarget{Backend: choice}
	case "opencode":
		if validSummaryModel(s.OpenCodeModel) {
			return SummaryTarget{choice, s.OpenCodeModel}
		}
	}
	return SummaryTarget{}
}

// OpenCode model IDs can themselves contain slashes.
func validSummaryModel(key string) bool {
	provider, id, _ := strings.Cut(key, "/")
	return provider != "" && id != "" && utf8.ValidString(key) && !strings.ContainsFunc(key, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
}

func (s Summarization) normalized() Summarization {
	if !validSummaryModel(s.OpenCodeModel) {
		s.OpenCodeModel = ""
	}
	for runtime, line := range map[string]*string{"codex": &s.Codex, "claude": &s.Claude, "opencode": &s.OpenCode} {
		if s.Target(runtime).Backend == "" {
			*line = "disabled"
		}
	}
	return s
}

func (c catalog) summarization(ctx context.Context) (Summarization, error) {
	var value string
	err := c.tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'summarization'`).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return Summarization{Codex: "codex", Claude: "claude", OpenCode: "disabled"}, nil
	}
	if err != nil {
		return Summarization{}, err
	}
	// Only an absent row gets defaults. Decode fields independently so a bad
	// field cannot enable a backend or change another runtime's choice.
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(value), &fields) != nil {
		fields = nil
	}
	field := func(name string) string {
		var v string
		if json.Unmarshal(fields[name], &v) != nil {
			return ""
		}
		return v
	}
	return Summarization{field("codex"), field("claude"), field("opencode"), field("openCodeModel")}.normalized(), nil
}

// Summarization reads the choices without probing registered folders.
func (s *Store) Summarization(ctx context.Context) (Summarization, error) {
	var out Summarization
	err := s.WithSummarization(ctx, func(choices Summarization) error {
		out = choices
		return nil
	})
	return out, err
}

// WithSummarization serializes a short run-store update with changes to the
// profile's choices, including those made by another process.
func (s *Store) WithSummarization(ctx context.Context, fn func(Summarization) error) error {
	return s.locked(ctx, func(c catalog) error {
		choices, err := c.summarization(ctx)
		if err != nil {
			return err
		}
		return fn(choices)
	})
}

// SetSummarization replaces all choices together. If supplied, prepare
// records pending run work under the previous settings before publishing.
func (s *Store) SetSummarization(ctx context.Context, choices Summarization, prepare func(Summarization) error) error {
	if choices.normalized() != choices {
		return ErrInvalid
	}
	value, err := json.Marshal(choices)
	if err != nil {
		return err
	}
	return s.locked(ctx, func(c catalog) error {
		if prepare != nil {
			previous, err := c.summarization(ctx)
			if err != nil {
				return err
			}
			if err := prepare(previous); err != nil {
				return err
			}
		}
		_, err := c.tx.ExecContext(ctx, `INSERT INTO settings (key,value) VALUES ('summarization',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, string(value))
		return err
	})
}
