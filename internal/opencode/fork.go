package opencode

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
)

const forkSlack = 5 * time.Second

func (a *Adapter) CheckFork(ctx context.Context, source runs.Run, mark string) error {
	if source.RuntimeSession == "" {
		return launch.ErrNativeUnavailable
	}
	if _, err := a.state(source.ID); err != nil {
		return errors.Join(launch.ErrNativeUnavailable, err)
	}
	read, cancel := context.WithTimeout(ctx, storageBound)
	defer cancel()
	srv, closeServer, err := a.readServer(read, source)
	if err == nil {
		defer closeServer()
		// An archive point may be absent if the pane was lost.
		at, _ := readCursor(mark)
		err = srv.checkSource(read, source.RuntimeSession, source.EndedAt, at.Archive)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil && !errors.Is(err, launch.ErrNativeUnavailable) {
		return errors.Join(launch.ErrNativeUnavailable, err)
	}
	return err
}

func (s *Server) checkSource(ctx context.Context, session string, endedAt *time.Time, archive *archivePoint) error {
	info, err := s.storedSession(ctx, session)
	if statusCode(err) == http.StatusNotFound {
		return launch.ErrNativeUnavailable
	}
	if err != nil {
		return err
	}
	messages, err := s.messages(ctx, session, "")
	if statusCode(err) == http.StatusNotFound {
		return launch.ErrNativeUnavailable
	}
	if err != nil {
		return err
	}
	if len(messages) == 0 {
		return fmt.Errorf("the session has no history to fork: %w", launch.ErrNativeUnavailable)
	}
	if archive != nil && (messages[len(messages)-1].ID != archive.Message || info.Time.Updated != archive.Updated) {
		return fmt.Errorf("the session changed after the run ended: %w", launch.ErrNativeUnavailable)
	}
	if endedAt != nil {
		limit := endedAt.Add(forkSlack).UnixMilli()
		if info.Time.Updated > limit || slices.ContainsFunc(messages, func(m message) bool {
			return m.Time.Created > limit
		}) {
			return fmt.Errorf("the session changed after the run ended: %w", launch.ErrNativeUnavailable)
		}
	}
	return nil
}

// prepareFork makes the copy once and then records its inherited message IDs.
// Created gates input until the snapshot is durable, including after a restart.
func (a *Adapter) prepareFork(ctx context.Context, runID string, st runState, srv *Server) (runState, error) {
	if st.Session == "" {
		if st.ForkAttempted {
			return st, fmt.Errorf("OpenCode did not confirm the fork: %w", launch.ErrNativeUnavailable)
		}
		if err := srv.checkSource(ctx, st.Fork, st.ForkEndedAt, nil); err != nil {
			if errors.Is(err, launch.ErrNativeUnavailable) {
				return st, err
			}
			return st, nil // The server may still be starting.
		}
		// 2.5.1 assigns the child's ID and does not accept an idempotency
		// key. If the reply is lost, a replay could create another child.
		st.ForkAttempted = true
		if err := a.save(runID, st); err != nil {
			return st, err
		}
		var child struct{ ID string }
		err := dataCall(ctx, srv, http.MethodPost, sessionPath(st.Fork)+"/fork", struct{}{}, &child)
		if err != nil || child.ID == "" || child.ID == st.Fork {
			if ctx.Err() != nil {
				return st, ctx.Err()
			}
			return st, fmt.Errorf("OpenCode did not confirm the fork: %w", launch.ErrNativeUnavailable)
		}
		st.Session = child.ID
		if err := a.save(runID, st); err != nil {
			return st, err
		}
	}

	inherited, err := srv.messages(ctx, st.Session, "")
	if err != nil {
		return st, nil
	}
	st.Inherited = make([]string, 0, len(inherited))
	for _, m := range inherited {
		st.Inherited = append(st.Inherited, m.ID)
	}
	slices.Sort(st.Inherited)
	st.Created = true
	return st, a.save(runID, st)
}

func (st runState) own(messages []message) []message {
	if st.Fork == "" {
		return messages
	}
	if !st.Created {
		return nil
	}
	return slices.DeleteFunc(messages, func(m message) bool {
		_, inherited := slices.BinarySearch(st.Inherited, m.ID)
		return inherited
	})
}
