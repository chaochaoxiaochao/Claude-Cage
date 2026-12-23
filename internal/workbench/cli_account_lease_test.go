package workbench

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func leaseRequest(t *testing.T, ctx context.Context, token, account string) *http.Request {
	t.Helper()
	body, _ := json.Marshal(cliAccountLeaseRequest{Token: token, Account: account, Command: []string{"claude", "--print", "it's"}})
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/desktop-local/claude-account-lease", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	return r
}

func TestCLIAccountLeaseHoldsTheSoleAccountUntilTheRunEnds(t *testing.T) {
	s := testServer(t)
	s.ready = true
	const id = "4067a4d286ebcffbed0b616d"
	if err := s.saveClaudeAccounts(claudeAccountList{Accounts: []claudeAccount{{ID: id, Label: "A", Source: "managed", Enabled: false, Status: "ready", Email: "a@example.org"}}}); err != nil {
		t.Fatal(err)
	}

	refused := httptest.NewRecorder()
	s.cliAccountLease(refused, leaseRequest(t, context.Background(), strings.Repeat("x", 64), "auto"))
	if refused.Code != http.StatusUnauthorized || len(s.mobileCLI.activeAccounts()) != 0 {
		t.Fatal("accepted a lease without the controller token", refused.Code)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.cliAccountLease(w, leaseRequest(t, ctx, s.token, "auto"))
	}()
	deadline := time.Now().Add(5 * time.Second)
	for s.mobileCLI.activeAccounts()[id] != 1 {
		if time.Now().After(deadline) {
			t.Fatal("the single unscheduled account was not leased", w.Body.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if w.Code != http.StatusOK || len(s.mobileCLI.activeAccounts()) != 0 {
		t.Fatal("lease was not released with its request", w.Code, s.mobileCLI.activeAccounts())
	}
	var reply cliAccountLeaseReply
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || reply.AccountID != id {
		t.Fatalf("lease reply: %+v %v", reply, err)
	}
	for _, want := range []string{"CAGE_LOGIN_OWNER=" + id, "CAGE_CLAUDE_ACCOUNT_ID=" + id, "CAGE_CLAUDE_SUBJECT=" + claudeIdentityHash("a@example.org", ""), `claude --print 'it'"'"'s'`} {
		if !strings.Contains(reply.Script, want) {
			t.Fatalf("script lacks %q: %s", want, reply.Script)
		}
	}
}

func TestCLIAccountLeaseRefusesAnAccountThatNeedsLogin(t *testing.T) {
	s := testServer(t)
	s.ready = true
	const id = "111111111111111111111111"
	if err := s.saveClaudeAccounts(claudeAccountList{Accounts: []claudeAccount{{ID: id, Source: "managed", Enabled: true, Status: "expired"}}}); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.cliAccountLease(w, leaseRequest(t, context.Background(), s.token, id))
	if w.Code != http.StatusConflict || len(s.mobileCLI.activeAccounts()) != 0 {
		t.Fatal("leased an account that needs login", w.Code, w.Body.String())
	}
}

func TestCLIAccountLeaseAutoFallsBackToReadyAccountWhenExhaustedOrUnscheduled(t *testing.T) {
	now := time.Now()
	exhausted := &claudeQuota{
		FiveHour:   &claudeWindow{UsedPercentage: 100, ResetsAt: now.Add(time.Hour).Unix(), ObservedAt: now.Unix()},
		ObservedAt: now.Unix(),
	}
	const (
		idDisabled = "111111111111111111111111"
		idEnabled  = "222222222222222222222222"
		idUnlinked = "333333333333333333333333"
		idExpired  = "444444444444444444444444"
	)

	t.Run("prefers enabled exhausted account over disabled ready account", func(t *testing.T) {
		s := testServer(t)
		s.ready = true
		if err := s.saveClaudeAccounts(claudeAccountList{Accounts: []claudeAccount{
			{ID: idDisabled, Label: "Disabled", Source: "managed", Enabled: false, Status: "ready", Email: "disabled@example.org"},
			{ID: idEnabled, Label: "Enabled", Source: "managed", Enabled: true, Status: "ready", Email: "enabled@example.org", Quota: exhausted},
		}}); err != nil {
			t.Fatal(err)
		}
		selection, release, err := s.leaseCLIAccount("auto")
		if err != nil {
			t.Fatalf("expected fallback to enabled exhausted account: %v", err)
		}
		defer release()
		if selection.ID != idEnabled {
			t.Fatalf("selected %q, want %q", selection.ID, idEnabled)
		}
	})

	t.Run("falls back to first ready linked account among multiple disabled accounts", func(t *testing.T) {
		s := testServer(t)
		s.ready = true
		if err := s.saveClaudeAccounts(claudeAccountList{Accounts: []claudeAccount{
			{ID: idExpired, Label: "Expired", Source: "managed", Enabled: false, Status: "expired", Email: "expired@example.org"},
			{ID: idUnlinked, Label: "Unlinked", Source: "managed", Enabled: false, Status: "ready", CodeUnlinked: true, Email: "unlinked@example.org"},
			{ID: idDisabled, Label: "Ready", Source: "managed", Enabled: false, Status: "ready", Email: "ready@example.org"},
		}}); err != nil {
			t.Fatal(err)
		}
		selection, release, err := s.leaseCLIAccount("auto")
		if err != nil {
			t.Fatalf("expected fallback to ready disabled account: %v", err)
		}
		defer release()
		if selection.ID != idDisabled {
			t.Fatalf("selected %q, want %q", selection.ID, idDisabled)
		}
	})

	t.Run("skips account with active login session during fallback", func(t *testing.T) {
		s := testServer(t)
		s.ready = true
		if err := s.saveClaudeAccounts(claudeAccountList{Accounts: []claudeAccount{
			{ID: idEnabled, Label: "LoggingIn", Source: "managed", Enabled: true, Status: "ready", Email: "enabled@example.org", Quota: exhausted},
			{ID: idDisabled, Label: "Fallback", Source: "managed", Enabled: false, Status: "ready", Email: "disabled@example.org"},
		}}); err != nil {
			t.Fatal(err)
		}
		s.terminals.mu.Lock()
		s.terminals.sessions = map[string]*terminalSession{
			"login-1": {id: "login-1", kind: "claude-login", claudeAccountID: idEnabled, physicalProfile: idEnabled, done: make(chan struct{})},
		}
		s.terminals.mu.Unlock()

		selection, release, err := s.leaseCLIAccount("auto")
		if err != nil {
			t.Fatalf("expected fallback to skip logging-in account: %v", err)
		}
		defer release()
		if selection.ID != idDisabled {
			t.Fatalf("selected %q, want %q", selection.ID, idDisabled)
		}
	})

	t.Run("refuses when no ready linked account exists", func(t *testing.T) {
		s := testServer(t)
		s.ready = true
		if err := s.saveClaudeAccounts(claudeAccountList{Accounts: []claudeAccount{
			{ID: idExpired, Label: "Expired", Source: "managed", Enabled: true, Status: "expired", Email: "expired@example.org"},
			{ID: idUnlinked, Label: "Unlinked", Source: "managed", Enabled: false, Status: "ready", CodeUnlinked: true, Email: "unlinked@example.org"},
		}}); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		s.cliAccountLease(w, leaseRequest(t, context.Background(), s.token, "auto"))
		if w.Code != http.StatusConflict || len(s.mobileCLI.activeAccounts()) != 0 {
			t.Fatalf("leased an ineligible account: %d %s", w.Code, w.Body.String())
		}
	})
}

func TestWorkbenchTerminalAutoFallsBackToReadyAccountWhenExhausted(t *testing.T) {
	now := time.Now()
	exhausted := &claudeQuota{
		FiveHour:   &claudeWindow{UsedPercentage: 100, ResetsAt: now.Add(time.Hour).Unix(), ObservedAt: now.Unix()},
		ObservedAt: now.Unix(),
	}
	const (
		idDisabled = "111111111111111111111111"
		idEnabled  = "222222222222222222222222"
	)

	s := testServer(t)
	if err := s.saveClaudeAccounts(claudeAccountList{Accounts: []claudeAccount{
		{ID: idDisabled, Label: "Disabled", Source: "managed", Enabled: false, Status: "ready", Email: "disabled@example.org"},
		{ID: idEnabled, Label: "Enabled", Source: "managed", Enabled: true, Status: "ready", Email: "enabled@example.org", Quota: exhausted},
	}}); err != nil {
		t.Fatal(err)
	}

	for _, requested := range []string{"", "auto"} {
		selection, err := s.selectWorkbenchTerminalClaudeAccount("claude", requested, false, s.workspace())
		if err != nil {
			t.Fatalf("requested=%q: expected fallback to ready account: %v", requested, err)
		}
		if selection.ID != idEnabled {
			t.Fatalf("requested=%q: selected %q, want %q", requested, selection.ID, idEnabled)
		}
	}

	selection, err := s.selectWorkbenchTerminalClaudeAccount("ccs sample", "auto", false, s.workspace())
	if err != nil || selection != (claudeSelection{}) {
		t.Fatalf("ccs terminal should not fall back to Cage pool: %#v %v", selection, err)
	}
}

func TestCLIAccountScriptRunsWithTheSelectedProfile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("guest shell integration runs on Unix")
	}
	if _, err := exec.LookPath("zsh"); err != nil {
		t.Skip("zsh is not installed")
	}
	home := t.TempDir()
	const managed = "111111111111111111111111"
	for _, tc := range []struct{ guestID, want string }{
		{"default", home + "/custom-config"},
		{managed, home + "/.local/share/cage/claude-accounts/" + managed + "/config"},
	} {
		observed := filepath.Join(t.TempDir(), "observed")
		script := cliAccountScript(claudeSelection{ID: managed, GuestID: tc.guestID, Subject: "expected"},
			[]string{"bash", "-c", `printf '%s|%s' "$CLAUDE_CONFIG_DIR/$CAGE_CLAUDE_ACCOUNT_ID/$CAGE_CLAUDE_SUBJECT" "${PATH%%:*}" > "$1"`, "probe", observed})
		cmd := exec.Command("bash", "-c", script)
		cmd.Env = []string{"HOME=" + home, "ZDOTDIR=" + home, "PATH=" + os.Getenv("PATH"), "CLAUDE_CONFIG_DIR=" + home + "/custom-config"}
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("guest launch: %v: %s", err, b)
		}
		b, err := os.ReadFile(observed)
		if err != nil || string(b) != tc.want+"/"+tc.guestID+"/expected|/usr/local/lib/cage-claude-bin" {
			t.Fatalf("profile, subject or claude shim lost: %s, %v", b, err)
		}
	}
	if got := cliAccountScript(claudeSelection{}, []string{"zsh", "-i"}); got != "exec zsh -i" {
		t.Fatal("a run without accounts changed its command", got)
	}
}
