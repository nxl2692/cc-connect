package wecom

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestWSMemberDirectorySurvivesRestartAndIPRejection(t *testing.T) {
	const openID = "encrypted-member"
	var requests atomic.Int32
	var blocked atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.Path {
		case "/cgi-bin/gettoken":
			if r.URL.Query().Get("corpsecret") != "test-secret" {
				t.Error("expected application credential")
			}
			w.Write([]byte(`{"errcode":0,"access_token":"test-token","expires_in":7200}`))
		case "/cgi-bin/batch/openuserid_to_userid":
			if blocked.Load() {
				w.Write([]byte(`{"errcode":60020}`))
				return
			}
			var request struct {
				IDs []string `json:"open_userid_list"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.IDs) != 1 || request.IDs[0] != openID {
				t.Error("expected a request to convert the incoming member ID")
			}
			w.Write([]byte(`{"errcode":0,"userid_list":[{"open_userid":"encrypted-member","userid":"member"}]}`))
		case "/cgi-bin/user/get":
			if got := r.URL.Query().Get("userid"); got != "member" {
				t.Errorf("member lookup used ID %q", got)
			}
			w.Write([]byte(`{"errcode":0,"name":"Display Name"}`))
		default:
			t.Errorf("unexpected API call %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()

	dataDir := t.TempDir()
	secretFile := filepath.Join(dataDir, "secret")
	if err := os.WriteFile(secretFile, []byte("test-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	options := map[string]any{
		"bot_id": "test-bot", "bot_secret": "test-bot-secret", "allow_from": "*",
		"directory_corp_id": "test-corp", "directory_secret_file": secretFile,
		"cc_data_dir": dataDir,
	}
	messages := make(chan *core.Message, 1)
	newPlatform := func() *WSPlatform {
		t.Helper()
		platform, err := newWebSocket(options)
		if err != nil {
			t.Fatal(err)
		}
		p := platform.(*WSPlatform)
		p.memberDirectory.api.apiBaseURL = api.URL
		p.handler = func(_ core.Platform, msg *core.Message) { messages <- msg }
		t.Cleanup(p.stopInboundQueues)
		return p
	}
	receive := func(p *WSPlatform, messageID, userID, name string) {
		t.Helper()
		body := wsMsgCallbackBody{MsgID: messageID, ChatType: "group", ChatID: "test-chat", MsgType: "text"}
		body.From.UserID, body.Text.Content = userID, "hello"
		p.handleMsgCallback(wsCallbackFrame(t, messageID, body))
		select {
		case msg := <-messages:
			if msg.UserName != name || msg.UserID != userID || msg.SessionKey != "wecom:test-chat:"+userID {
				t.Fatalf("received name %q, ID %q, session %q", msg.UserName, msg.UserID, msg.SessionKey)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("message was not delivered")
		}
	}

	receive(newPlatform(), "first", openID, "Display Name")
	if got := requests.Load(); got != 3 {
		t.Fatalf("made %d API calls for the first message, want 3", got)
	}

	blocked.Store(true)
	restarted := newPlatform()
	receive(restarted, "cached", openID, "Display Name")
	if got := requests.Load(); got != 3 {
		t.Fatalf("cache hit after restart made an API call, total %d", got)
	}
	receive(restarted, "uncached", "unseen-member", "unseen-member")
	receive(restarted, "still-cached", openID, "Display Name")
	if got := requests.Load(); got != 5 {
		t.Fatalf("made %d API calls, want one token and one rejected lookup after restart", got)
	}
}
