package history

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

const codexUsageURL = "https://chatgpt.com/backend-api/wham/usage"

// A new tick supersedes an unfinished read. There is at most one scheduled
// Codex read, and neither its network call nor Pi can delay Claude's poller.
func (s *Service) pollCodex(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		poll, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			acc, readings, errFetch := s.codex(poll)
			if errFetch != nil {
				if poll.Err() == nil {
					log.Warnf("history: Codex usage: %v", errFetch)
				}
				return
			}
			if errInsert := s.store.insert(poll, s.now(), acc, readings); errInsert != nil {
				log.Warn("history: could not store Codex usage")
			}
		}()
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
		cancel()
		<-done
	}
}

// Pi owns the login and refresh lock. Never propagate command output, raw
// request errors or response bodies to the dashboard or logs.
func piToken(ctx context.Context, pi string) (string, string, error) {
	if !filepath.IsAbs(pi) {
		return "", "", errors.New("expected an absolute path to Pi")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, pi, "auth", "print-bearer-token", "--provider", "openai-codex")
	cmd.Stderr = io.Discard
	cmd.WaitDelay = time.Second
	out, errRun := cmd.Output()
	if errRun != nil {
		return "", "", errors.New("could not get a Pi login")
	}
	token := strings.TrimSpace(string(out))
	parts := strings.Split(token, ".")
	missing := errors.New("could not identify the Pi account")
	if len(parts) != 3 {
		return "", "", missing
	}
	payload, errDecode := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct {
		Auth struct {
			AccountID string `json:"chatgpt_account_id"`
		} `json:"https://api.openai.com/auth"`
	}
	if errDecode != nil || json.Unmarshal(payload, &claims) != nil || strings.TrimSpace(claims.Auth.AccountID) == "" {
		return "", "", missing
	}
	return token, claims.Auth.AccountID, nil
}

func fetchCodex(ctx context.Context, pi string, transport http.RoundTripper) (account, []reading, error) {
	acc := account{uuid: "codex:"}
	token, id, errToken := piToken(ctx, pi)
	if errToken != nil {
		return acc, nil, errToken
	}
	acc.uuid += id
	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, codexUsageURL, nil)
	if errReq != nil {
		return acc, nil, errors.New("quota request failed")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("ChatGPT-Account-Id", id)
	// Use a single round trip. Never follow a redirect with Pi's credentials.
	resp, errDo := transport.RoundTrip(req)
	if errDo != nil {
		return acc, nil, errors.New("quota request failed")
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Warn("history: could not close Codex response")
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return acc, nil, errors.New("quota unavailable")
	}
	var data struct {
		AccountID string `json:"account_id"`
		Email     string `json:"email"`
		RateLimit struct {
			Primary   *codexWindow `json:"primary_window"`
			Secondary *codexWindow `json:"secondary_window"`
		} `json:"rate_limit"`
	}
	body, errRead := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if errRead != nil || json.Unmarshal(body, &data) != nil || (data.AccountID != "" && data.AccountID != id) {
		return acc, nil, errors.New("invalid quota response")
	}
	acc.email = data.Email
	var readings []reading
	for _, w := range []*codexWindow{data.RateLimit.Primary, data.RateLimit.Secondary} {
		if w == nil || w.Percent == nil || *w.Percent < 0 || *w.Percent > 100 {
			continue
		}
		var window string
		switch w.Seconds {
		case 5 * 3600:
			window = "5h"
		case 7 * 86400:
			window = "weekly"
		default:
			continue
		}
		if len(readings) > 0 && readings[0].window == window {
			continue
		}
		r := reading{window: window, utilization: *w.Percent}
		if w.ResetAt > 0 {
			reset := time.Unix(w.ResetAt, 0).UTC()
			if reset.Year() < 1970 || reset.Year() > 9999 {
				return acc, nil, errors.New("invalid quota reset")
			}
			r.resetsAt = &reset
		}
		readings = append(readings, r)
	}
	if len(readings) == 0 {
		return acc, nil, errors.New("no supported quota windows")
	}
	return acc, readings, nil
}

type codexWindow struct {
	Seconds int      `json:"limit_window_seconds"`
	Percent *float64 `json:"used_percent"`
	ResetAt int64    `json:"reset_at"`
}
