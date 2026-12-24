package admin

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

type oauthSession struct {
	Verifier    string
	State       string
	RedirectURI string
	CreatedAt   time.Time
}

func randomURLToken(size int) (string, error) {
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}
func (h *Handler) startOAuth(w http.ResponseWriter, r *http.Request) {
	var input struct {
		EmailHint string `json:"email_hint"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	verifier, err := randomURLToken(32)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	nonce, err := randomURLToken(32)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	sessionID, err := randomURLToken(16)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	stateNonce, err := randomURLToken(16)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	state := sessionID + "." + stateNonce
	redirect := "https://platform.openai.com/auth/callback"
	deviceID, err := randomUUID()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	params := url.Values{"issuer": {"https://auth.openai.com"}, "client_id": {"app_2SKx67EdpoN0G6j64rFvigXD"}, "audience": {"https://api.openai.com/v1"}, "redirect_uri": {redirect}, "device_id": {deviceID}, "screen_hint": {"login_or_signup"}, "max_age": {"0"}, "scope": {"openid profile email offline_access"}, "response_type": {"code"}, "response_mode": {"query"}, "state": {state}, "nonce": {nonce}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}, "auth0Client": {"eyJuYW1lIjoiYXV0aDAtc3BhLWpzIiwidmVyc2lvbiI6IjEuMjEuMCJ9"}}
	if strings.TrimSpace(input.EmailHint) != "" {
		params.Set("login_hint", strings.TrimSpace(input.EmailHint))
	}
	h.oauthMu.Lock()
	h.oauth[sessionID] = oauthSession{Verifier: verifier, State: state, RedirectURI: redirect, CreatedAt: time.Now()}
	for id, session := range h.oauth {
		if time.Since(session.CreatedAt) > 10*time.Minute {
			delete(h.oauth, id)
		}
	}
	h.oauthMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]string{"session_id": sessionID, "authorize_url": "https://auth.openai.com/api/accounts/authorize?" + params.Encode(), "expires_in": "600", "redirect_uri_prefix": redirect})
}
func randomUUID() (string, error) {
	data := make([]byte, 16)
	if _, err := rand.Read(data); err != nil {
		return "", err
	}
	data[6] = (data[6] & 0x0f) | 0x40
	data[8] = (data[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", data[0:4], data[4:6], data[6:8], data[8:10], data[10:16]), nil
}
func (h *Handler) finishOAuth(w http.ResponseWriter, r *http.Request) {
	var input struct {
		SessionID     string  `json:"session_id"`
		Callback      string  `json:"callback"`
		TargetGroupID *string `json:"target_group_id"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	code, state := "", ""
	raw := strings.TrimSpace(input.Callback)
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		parsed, err := url.Parse(raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "callback URL 无效"})
			return
		}
		code = parsed.Query().Get("code")
		state = parsed.Query().Get("state")
	} else {
		code = raw
	}
	if code == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少 code 或 callback URL"})
		return
	}
	sessionID := input.SessionID
	if state != "" {
		sessionID = strings.SplitN(state, ".", 2)[0]
	}
	h.oauthMu.Lock()
	session, ok := h.oauth[sessionID]
	if ok && state != "" && state != session.State {
		ok = false
	}
	if ok {
		delete(h.oauth, sessionID)
	}
	h.oauthMu.Unlock()
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "OAuth 会话已过期或不存在"})
		return
	}
	tokenURL := strings.TrimSpace(os.Getenv("CHATGPT2API_GO_OAUTH_TOKEN_URL"))
	if tokenURL == "" {
		tokenURL = "https://auth.openai.com/api/accounts/oauth/token"
	}
	payload := map[string]any{"client_id": "app_2SKx67EdpoN0G6j64rFvigXD", "code_verifier": session.Verifier, "grant_type": "authorization_code", "code": code, "redirect_uri": session.RedirectURI}
	encoded, _ := json.Marshal(payload)
	request, _ := http.NewRequest(http.MethodPost, tokenURL, bytes.NewReader(encoded))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response, err := h.store.HTTPClientDefault(60*time.Second, false).Do(request)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "换 token 网络异常: " + err.Error()})
		return
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("OAuth 换取 token 失败：HTTP %d", response.StatusCode)})
		return
	}
	var tokens map[string]any
	if err := json.Unmarshal(data, &tokens); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "OAuth 响应无效"})
		return
	}
	access := firstText(tokens, "access_token")
	refresh := firstText(tokens, "refresh_token")
	if access == "" || refresh == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "OpenAI 没有返回完整的 access_token 和 refresh_token"})
		return
	}
	accountData := map[string]any{"source_type": "web", "refresh_token": refresh, "id_token": firstText(tokens, "id_token")}
	if input.TargetGroupID != nil && *input.TargetGroupID != "" && *input.TargetGroupID != "__ungrouped__" {
		accountData["group_id"] = *input.TargetGroupID
	}
	account, inserted, err := h.store.SaveUpstreamAccount(access, accountData)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	added, skipped := 0, 0
	if inserted {
		added = 1
	} else {
		skipped = 1
	}
	items := []map[string]any{h.store.accountProjection(account)}
	writeJSON(w, http.StatusOK, accountMutationPayload(added, skipped, 0, 0, 0, 0, items, []string{account.ManagementID}, []map[string]string{}, "OAuth 登录完成", "账号已保存"))
}

var _ = errors.New
