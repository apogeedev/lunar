package opencode2

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/apogeedev/lunar/internal/onboarding"
)

func loginOAuth(ctx context.Context, h onboarding.Handle, srv *Server, i loginIntegration, m loginMethod, answer map[string]any) error {
	path := i.path() + "/connect/oauth"
	payload := struct {
		MethodID string         `json:"methodID"`
		Answer   map[string]any `json:"answer,omitempty"`
	}{m.ID, answer}
	var started struct {
		Data struct {
			AttemptID    string `json:"attemptID"`
			URL          string `json:"url"`
			Instructions string `json:"instructions"`
			Mode         string `json:"mode"`
			Paste        bool   `json:"paste"`
			Time         struct {
				Expires float64 `json:"expires"`
			} `json:"time"`
		} `json:"data"`
	}
	if err := srv.call(ctx, http.MethodPost, path, payload, &started); err != nil || started.Data.AttemptID == "" {
		return loginStep(ctx, "login_failed", "The provider could not start sign-in. Check your answers and try again.")
	}
	a := started.Data
	path += "/" + url.PathEscape(a.AttemptID)
	complete := false
	defer func() {
		if !complete {
			cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			srv.call(cleanup, http.MethodDelete, path, nil, nil)
		}
	}()
	failed := func() error {
		return loginStep(ctx, "login_failed", "Sign-in was not completed. Log in again.")
	}
	if a.Time.Expires <= 0 || a.URL == "" || (a.Mode != "code" && a.Mode != "auto") {
		return failed()
	}
	attempt, cancel := context.WithDeadline(ctx, time.UnixMilli(int64(a.Time.Expires)))
	defer cancel()
	if attempt.Err() != nil {
		return failed()
	}
	if err := h.Publish(onboarding.Event{Kind: onboarding.EventBrowser, URL: a.URL, Detail: a.Instructions}); err != nil {
		var step *onboarding.StepError
		if errors.As(err, &step) {
			out := *step
			out.Command = terminalStep(i, m, "").Command
			return &out
		}
		return failed()
	}
	submit := func(ctx context.Context, label string) error {
		code, err := h.Ask(ctx, onboarding.Event{
			Kind: onboarding.EventInput, Label: label, Masked: true, URL: a.URL, Detail: a.Instructions,
		})
		if err != nil {
			return err
		}
		payload := struct {
			Code string `json:"code"`
		}{code}
		return srv.call(ctx, http.MethodPost, path+"/complete", payload, nil)
	}

	switch {
	case a.Mode == "code":
		complete = submit(attempt, "Authorization code") == nil && pollOAuth(attempt, srv, path)
	case a.Paste:
		// The browser can finish while the paste question is open. Cancel the
		// losing operation and wait for it before cleaning up the attempt.
		wait, stop := context.WithCancel(attempt)
		result := make(chan bool, 1)
		go func() {
			complete := pollOAuth(wait, srv, path)
			stop()
			result <- complete
		}()
		if err := submit(wait, "Authorization redirect URL"); err != nil {
			stop()
		}
		complete = <-result
	default:
		complete = pollOAuth(attempt, srv, path)
	}
	if !complete {
		return failed()
	}
	return nil
}

func pollOAuth(ctx context.Context, srv *Server, path string) bool {
	poll := time.NewTicker(250 * time.Millisecond)
	defer poll.Stop()
	for {
		var result struct {
			Data struct {
				Status string `json:"status"`
			} `json:"data"`
		}
		if err := srv.call(ctx, http.MethodGet, path, nil, &result); err != nil {
			return false
		}
		switch result.Data.Status {
		case "complete":
			return true
		case "pending":
			select {
			case <-ctx.Done():
				return false
			case <-poll.C:
			}
		default:
			return false
		}
	}
}
