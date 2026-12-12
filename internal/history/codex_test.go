package history

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func fakePi(t *testing.T, claims string) (string, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell fixture")
	}
	pi := filepath.Join(t.TempDir(), "pi")
	token := "header." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".private"
	script := `#!/bin/sh
[ "$*" = 'auth print-bearer-token --provider openai-codex' ] || exit 1
echo 'private' >&2
echo '` + token + "'\n"
	if err := os.WriteFile(pi, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return pi, token
}

const testClaims = `{"https://api.openai.com/auth":{"chatgpt_account_id":"a"}}`

func TestCodexLiveAndHistory(t *testing.T) {
	pi, token := fakePi(t, testClaims)
	accounts := &fakeAccounts{}
	s := newTestService(t, accounts)
	const body = `{"account_id":"a","email":"a@example.com","rate_limit":{
		"primary_window":{"limit_window_seconds":604800,"used_percent":10.5,"reset_at":1800000000},
		"secondary_window":{"limit_window_seconds":18000,"used_percent":0,"reset_at":1800000300}}}`
	calls := 0
	s.codex = func(ctx context.Context) (account, []reading, error) {
		return fetchCodex(ctx, pi, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.Method != "GET" || r.URL.String() != codexUsageURL || r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("ChatGPT-Account-Id") != "a" {
				t.Error("wrong quota request")
			}
			return respond(200, body)(ctx)
		}))
	}
	for range 2 {
		rec := serve(t, s, "/usage/codex", "Bearer "+testKey)
		want := `[{"account":"codex:a","email":"a@example.com","window":"weekly","utilization":10.5,"resets_at":"2027-01-15T08:00:00Z","fetched_at":"2027-01-15T08:00:00Z"},` +
			`{"account":"codex:a","email":"a@example.com","window":"5h","utilization":0,"resets_at":"2027-01-15T08:05:00Z","fetched_at":"2027-01-15T08:00:00Z"}]`
		if rec.Code != 200 || rec.Body.String() != want {
			t.Errorf("unexpected /usage/codex: %s", rec.Body)
		}
	}
	if calls != 2 || len(accounts.requests) != 0 {
		t.Fatal("live reads must go directly to Codex each time")
	}
	if rec := serve(t, s, "/history", "Bearer "+testKey); rec.Body.String() != `{"accounts":[],"samples":[]}` {
		t.Fatal("live usage wrote history")
	}
}

func TestCodexFailuresAndPartialLimits(t *testing.T) {
	pi, _ := fakePi(t, testClaims)
	noID, _ := fakePi(t, `{}`)
	for _, tc := range []struct {
		pi     string
		status int
		body   string
	}{
		{noID, 200, ""},
		{"pi", 200, ""},
		{pi, 0, ""},
		{pi, 302, "private"},
		{pi, 401, "private"},
		{pi, 200, "private"},
		{pi, 200, `{"rate_limit":{"primary_window":{"limit_window_seconds":18000,"used_percent":101}}}`},
		{pi, 200, `{"account_id":"private","rate_limit":{"primary_window":{"limit_window_seconds":18000,"used_percent":12}}}`},
		{pi, 200, `{"rate_limit":{"primary_window":{"limit_window_seconds":18000},"secondary_window":{"limit_window_seconds":86400,"used_percent":10}}}`},
	} {
		s := newTestService(t, &fakeAccounts{})
		s.codex = func(ctx context.Context) (account, []reading, error) {
			return fetchCodex(ctx, tc.pi, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if tc.pi != pi {
					t.Fatal("request without an identity")
				}
				if tc.status == 0 {
					return nil, errors.New("private")
				}
				return respond(tc.status, tc.body)(ctx)
			}))
		}
		got := serve(t, s, "/usage/codex", "Bearer "+testKey).Body.String()
		if !strings.Contains(got, `"error":`) || !strings.Contains(got, `"account":"codex:`) || strings.Contains(got, "private") || strings.Contains(got, "utilization") {
			t.Errorf("expected a safe account error, got %s", got)
		}
	}
	_, readings, err := fetchCodex(t.Context(), pi, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return respond(200, `{"rate_limit":{"primary_window":{"limit_window_seconds":3600,"used_percent":1},"secondary_window":{"limit_window_seconds":18000,"used_percent":2}}}`)(r.Context())
	}))
	if err != nil || len(readings) != 1 || readings[0].window != "5h" || readings[0].utilization != 2 || readings[0].resetsAt != nil {
		t.Fatal("wanted only the recognized five-hour window with unknown reset")
	}
}

func TestStalledCodexDoesNotBlockClaude(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestService(t, &fakeAccounts{
			auths:     []*coreauth.Auth{claudeAuth("a", "a", "a@example.com")},
			responses: map[string]func(context.Context) (*http.Response, error){"a": respond(200, bothWindows)},
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s.done = make(chan struct{})
		s.now = time.Now
		calls := 0
		release := make(chan struct{})
		s.codex = func(ctx context.Context) (account, []reading, error) {
			calls++
			if calls == 1 {
				select {
				case <-ctx.Done():
					t.Error("sampling tick canceled an active read")
					return account{}, nil, ctx.Err()
				case <-release:
					return account{uuid: "codex:a", email: "a@example.com"}, []reading{{window: "5h", utilization: 8}}, nil
				}
			}
			return account{}, nil, errors.New("no identity")
		}
		go s.run(ctx, defaultInterval)
		synctest.Wait()
		if rec := serve(t, s, "/usage", "Bearer "+testKey); !strings.Contains(rec.Body.String(), `"utilization":56`) {
			t.Fatal("Claude live data unavailable")
		}
		// The first Codex request outlives a tick. Claude still records both windows.
		<-time.After(defaultInterval)
		synctest.Wait()
		if samples, err := s.store.all(t.Context()); err != nil || calls != 1 || len(samples) != 4 {
			t.Errorf("while stalled: %d samples, %d Codex attempts, %v", len(samples), calls, err)
		}
		close(release)
		synctest.Wait()
		<-time.After(defaultInterval)
		synctest.Wait()
		cancel()
		<-s.done
		samples, err := s.store.all(t.Context())
		if err != nil || calls != 2 || len(samples) != 7 {
			t.Fatalf("got %d samples, %d Codex attempts, %v", len(samples), calls, err)
		}
		var codex int
		for _, smp := range samples {
			if smp.account == "codex:a" && smp.utilization == 8 {
				codex++
			}
		}
		if codex != 1 {
			t.Fatalf("got %d Codex samples, want only the successful read", codex)
		}
	})
}
