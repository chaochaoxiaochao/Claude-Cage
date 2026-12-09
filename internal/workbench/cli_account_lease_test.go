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
