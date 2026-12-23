package workbench

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"al.essio.dev/pkg/shellescape"
)

// A `cage run --claude-account` process holds its account for as long as this
// request stays open. The launcher authenticates it with the private
// controller record, like the other desktop-local routes.
type cliAccountLeaseRequest struct {
	Token   string   `json:"token"`
	Account string   `json:"account"`
	Command []string `json:"command"`
}

type cliAccountLeaseReply struct {
	AccountID string `json:"account_id"`
	Script    string `json:"script"`
}

var errNoClaudeAllocation = errors.New("暂无可分配的 Claude 账号。请在账号面板检查登录、参与状态和额度重置时间")

func (s *Server) cliAccountLease(w http.ResponseWriter, r *http.Request) {
	var request cliAccountLeaseRequest
	if !readJSON(w, r, &request, 256<<10) {
		return
	}
	if s.clientOnly || !equalSecret(request.Token, s.token) {
		http.Error(w, "Launcher refused", http.StatusUnauthorized)
		return
	}
	if len(request.Command) == 0 || (request.Account != "auto" && !validClaudeID(request.Account)) {
		http.Error(w, "需要 --claude-account auto 或账号 ID，以及要运行的命令", http.StatusBadRequest)
		return
	}
	selection, release, err := s.leaseCLIAccount(request.Account)
	if err != nil {
		status := http.StatusConflict
		if errors.Is(err, errTerminalBusy) {
			status = http.StatusServiceUnavailable
		}
		http.Error(w, err.Error(), status)
		return
	}
	defer release()
	reply := cliAccountLeaseReply{AccountID: selection.ID, Script: cliAccountScript(selection, request.Command)}
	if selection.ID != "" {
		if reply.Script, err = s.routeAccountCommand(r.Context(), selection.ID, reply.Script); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	if err := json.NewEncoder(w).Encode(reply); err != nil {
		return
	}
	_ = http.NewResponseController(w).Flush()
	select {
	case <-r.Context().Done():
	case <-s.lifetimeContext().Done():
	}
}

func (s *Server) leaseCLIAccount(requested string) (claudeSelection, func(), error) {
	var empty claudeSelection
	if !s.op.TryLock() {
		return empty, nil, errTerminalBusy
	}
	defer s.op.Unlock()
	s.mu.Lock()
	ready, closing, update := s.ready, s.closing, s.guestUpdateRequired
	s.mu.Unlock()
	if closing || !ready {
		return empty, nil, errTerminalNotReady
	}
	selection, err := s.selectClaudeAccount(requested, false, "")
	if requested == "auto" && errors.Is(err, errNoClaudeAllocation) {
		selection, err = s.fallbackClaudeAccount(err)
	}
	if err != nil {
		return empty, nil, err
	}
	if selection.ID == "" {
		return selection, func() {}, nil
	}
	if update {
		return empty, nil, errGuestUpdateRequired
	}
	if selection.Subject == "" || !validClaudeGuestID(selection.GuestID) {
		return empty, nil, errors.New("Claude 账号状态已变化，请重试")
	}
	if _, err := s.terminals.existingProfileLogin(selection, false); err != nil {
		return empty, nil, err
	}
	release := s.mobileCLI.holdAccount(selection.ID)
	s.noteClaudeSelection(selection.ID, "")
	return selection, release, nil
}

// When automatic scheduling finds no account with remaining quota or enabled
// participation, fall back to a ready account so CLI runs stay aligned with
// the Workbench terminal selector. Prefer enrolled accounts before unscheduled
// ones, and skip profiles currently completing a login.
func (s *Server) fallbackClaudeAccount(cause error) (claudeSelection, error) {
	s.claudeAccounts.mu.Lock()
	list, err := s.loadClaudeAccounts()
	s.claudeAccounts.mu.Unlock()
	if err != nil {
		return claudeSelection{}, err
	}
	for _, wantEnabled := range []bool{true, false} {
		for _, a := range list.Accounts {
			if a.Enabled != wantEnabled || a.Status != "ready" || a.CodeUnlinked || a.Email == "" {
				continue
			}
			candidate := claudeSelection{ID: a.ID, GuestID: a.guestID()}
			if _, conflict := s.terminals.existingProfileLogin(candidate, false); conflict != nil {
				continue
			}
			return s.selectClaudeAccount(a.ID, false, "")
		}
	}
	return claudeSelection{}, cause
}

// The command runs with the same profile environment and claude shim as a
// Workbench Claude terminal. A login shell restores PATH after an account
// network route has passed through sudo.
func cliAccountScript(selection claudeSelection, command []string) string {
	quoted := make([]string, len(command))
	for i, word := range command {
		quoted[i] = shellescape.Quote(word)
	}
	argv := strings.Join(quoted, " ")
	if selection.ID == "" {
		return "exec " + argv
	}
	env := "export CAGE_CLAUDE_ACCOUNT_ID=" + shellescape.Quote(selection.GuestID) +
		" CAGE_CLAUDE_SUBJECT=" + shellescape.Quote(selection.Subject) + "; "
	if selection.GuestID != "default" {
		env += `export CLAUDE_CONFIG_DIR="$HOME/.local/share/cage/claude-accounts/$CAGE_CLAUDE_ACCOUNT_ID/config"; `
	}
	return env + "exec zsh -l -c " + shellescape.Quote(`export PATH="/usr/local/lib/cage-claude-bin:$PATH"; exec "$@"`) + " cage-run " + argv
}

// ClaudeAccountLease is an account held by this process until Close.
type ClaudeAccountLease struct {
	AccountID string
	Script    string
	body      io.Closer
}

func (l *ClaudeAccountLease) Close() { _ = l.body.Close() }

// LeaseClaudeAccount asks the running controller of configPath to select an
// account ("auto" or an ID) for command. Script is the guest shell command
// that runs command with that account.
func LeaseClaudeAccount(ctx context.Context, configPath, account string, command []string) (*ClaudeAccountLease, error) {
	profile := filepath.Dir(configPath)
	if controllerLockFree(profile) {
		return nil, errCLILeaseUnavailable
	}
	c, err := openController(profile)
	if errors.Is(err, errControllerUnavailable) {
		return nil, errCLILeaseUnavailable
	}
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(cliAccountLeaseRequest{Token: c.record.Token, Account: account, Command: command})
	if err != nil {
		return nil, err
	}
	// The response stays open for the life of the run, so only the dial and
	// the first reply are bounded.
	client := &http.Client{Transport: &http.Transport{Proxy: nil, ResponseHeaderTimeout: 30 * time.Second}, CheckRedirect: c.client.CheckRedirect}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.origin+"/api/desktop-local/claude-account-lease", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Origin", c.origin)
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			return nil, errCLILeaseUnavailable
		}
		if res.StatusCode == http.StatusServiceUnavailable && attempt < 20 {
			res.Body.Close()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
			continue
		}
		if res.StatusCode == http.StatusNotFound {
			res.Body.Close()
			return nil, errors.New("当前 Cage 后台版本不支持 --claude-account，请重启 Cage 完成更新")
		}
		if res.StatusCode != http.StatusOK {
			reason := refusalText(res.Body)
			res.Body.Close()
			if reason == "" {
				reason = res.Status
			}
			return nil, errors.New("Cage 未分配 Claude 账号：" + reason)
		}
		var reply cliAccountLeaseReply
		line, err := bufio.NewReader(io.LimitReader(res.Body, 1<<20)).ReadBytes('\n')
		if err != nil || json.Unmarshal(line, &reply) != nil || reply.Script == "" || (reply.AccountID != "" && !validClaudeID(reply.AccountID)) {
			res.Body.Close()
			return nil, errors.New("Cage 后台返回了无效的账号分配")
		}
		return &ClaudeAccountLease{AccountID: reply.AccountID, Script: reply.Script, body: res.Body}, nil
	}
}

var errCLILeaseUnavailable = errors.New("Cage 后台未运行，无法分配 Claude 账号。请先打开 Cage")
