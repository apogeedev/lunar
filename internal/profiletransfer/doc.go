// Package profiletransfer copies the data of an idle Lunar board into a new,
// independent data root: an import from a stopped command line folder or an
// earlier export, and an export that makes a folder the command line can serve.
// It is a local engine only. It has no UI, catalog or live app coordination;
// a coordinator calls it with the source already stopped or quiesced.
//
// A transfer has two steps, so the caller decides when anything becomes visible:
//
//	staged, err := profiletransfer.StageExternal(ctx, source, dest)
//	if err != nil {
//		return err // nothing is left behind
//	}
//	if err := staged.Publish(); err != nil { // atomic, never replaces
//		staged.Discard()
//	}
//
// StageExternal takes a folder that no Lunar process uses. It takes the shared
// profile.lock of package profile exclusively, so the app and every command
// line process are excluded for the time of the copy. A legacy folder with no
// profile.lock is checked without creating one, by looking for the file locks
// that live SQLite connections and the run supervisor hold. A source that is
// not opened by this process is never opened for writing, and its files, WAL
// included, are only read.
//
// StageManaged takes a source of the running app that its coordinator has
// quiesced: no stores are writing and the caller holds the exclusive profile
// lock, which the engine checks it can see held. The databases are read through
// read-only SQLite connections.
//
// Either way every database is copied with SQLite's VACUUM INTO, which writes
// one consistent snapshot of what was committed, WAL included. Only the three
// required databases (and the desktop one, when present) are read; nothing else
// of the source is looked at, let alone copied, so working repositories, hooks,
// locks, tmux state, caches and credentials stay behind. The copy is refused
// unless every run has ended and disconnected runs or unconfirmed stops were
// explicitly orphaned. The engine performs no SSH operations.
//
// The copy keeps run IDs, working directories and registered folders and their
// IDs for display, but not the tmux identity of ended runs, which belongs to
// the source root. It gets a new settings.instance, so that what a browser keeps
// for the source is not applied to it, and a new settings.installation, so that
// it never shares a relay or tmux namespace on a remote machine with the source.
// Registered remote machines and directories are copied with their IDs, as they
// hold destinations, paths and display text. SSH destinations can include
// usernames and hostnames. Ended remote history keeps its display metadata
// and synced events. The copy has no remote control bindings, retry state
// or trust grants. A user must approve SSH access anew.
package profiletransfer
