package wecom

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestHandleMsgCallback_FileAndFollowingInstructionStayTogether(t *testing.T) {
	for _, scenario := range []string{"merge", "quoted"} {
		t.Run(scenario, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(started)
				<-release
				w.Header().Set("Content-Disposition", `attachment; filename="trace.har"`)
				_, _ = w.Write([]byte(`{"log":{"entries":[]}}`))
			}))
			platform, err := newWebSocket(map[string]any{"bot_id": "bot", "bot_secret": "test", "allow_from": "*", "attachment_merge_window_ms": 100})
			if err != nil {
				t.Fatal(err)
			}
			p := platform.(*WSPlatform)
			captured := make(chan *core.Message, 4)
			p.handler = func(_ core.Platform, msg *core.Message) { captured <- msg }
			t.Cleanup(func() { once.Do(func() { close(release) }); _ = p.Stop(); srv.Close() })
			send := func(id, user, kind, text string) {
				body := wsMsgCallbackBody{MsgID: id, ChatID: "group", ChatType: "group", MsgType: kind}
				body.From.UserID = user
				body.Text.Content = text
				if scenario == "quoted" && id == "explanation" {
					body.Quote = &wsQuoteBlock{MsgType: "text", Text: &struct {
						Content string `json:"content"`
					}{Content: "another alert"}}
				}
				if kind == "file" {
					body.File = &struct {
						URL    string `json:"url"`
						Aeskey string `json:"aeskey"`
					}{URL: srv.URL}
				}
				p.handleMsgCallback(wsCallbackFrame(t, "req-"+id, body))
			}
			send("file", "alice", "file", "")
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("file download did not start")
			}
			send("explanation", "alice", "text", "check updateStatus in this HAR")
			send("other-user", "bob", "text", "independent request")
			select {
			case msg := <-captured:
				if msg.UserID != "bob" {
					t.Fatalf("instruction overtook its file download: %+v", msg)
				}
			case <-time.After(time.Second):
				t.Fatal("one user's download blocked another user")
			}
			// ACKs must continue on the reader while a media request is pending.
			ack := make(chan wsAckResult, 1)
			p.pendingAcks.Store("ack-during-download", ack)
			p.handleFrame(wsFrame{Headers: wsFrameHeaders{ReqID: "ack-during-download"}})
			select {
			case <-ack:
			default:
				t.Fatal("media download blocked ACK dispatch")
			}
			once.Do(func() { close(release) })
			select {
			case msg := <-captured:
				if scenario == "quoted" {
					if msg.MessageID != "file" || len(msg.Files) != 1 {
						t.Fatal("quoted instruction consumed an unrelated pending file")
					}
					select {
					case next := <-captured:
						if next.MessageID != "explanation" || next.QuotedContent != "another alert" || len(next.Files) != 0 {
							t.Fatal("explicit quote lost its own context")
						}
					case <-time.After(time.Second):
						t.Fatal("quoted instruction was not delivered separately")
					}
					return
				}
				if msg.Content != "check updateStatus in this HAR" || len(msg.Files) != 1 || msg.Files[0].FileName != "trace.har" || msg.MessageID != "explanation" {
					t.Fatalf("file and instruction were not one request: %+v", msg)
				}
				if rc := msg.ReplyCtx.(wsReplyContext); rc.reqID != "req-explanation" {
					t.Fatal("merged reply quotes the file instead of its instruction")
				}
			case <-time.After(time.Second):
				t.Fatal("merged request was not delivered")
			}
		})
	}
}

func TestParseContentDispositionFilename(t *testing.T) {
	t.Parallel()
	got := parseContentDispositionFilename(`attachment; filename="doc.pdf"`)
	if got != "doc.pdf" {
		t.Fatalf("got %q", got)
	}
	got = parseContentDispositionFilename(`attachment; filename*=UTF-8''%E4%B8%AD.txt`)
	if got != "中.txt" {
		t.Fatalf("got %q", got)
	}
}

func TestWsCollectInboundParts_fileAndQuote(t *testing.T) {
	t.Parallel()
	raw := `{
		"msgid": "1",
		"aibotid": "bot",
		"chatid": "c1",
		"chattype": "single",
		"from": {"userid": "u1"},
		"msgtype": "file",
		"file": {"url": "https://example.com/f", "aeskey": "YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXo="}
	}`
	var body wsMsgCallbackBody
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatal(err)
	}
	current, quoted := wsCollectInboundParts(&body)
	if len(current.content) != 0 || len(current.images) != 0 || len(current.files) != 1 || current.files[0].URL != "https://example.com/f" || len(quoted.content) != 0 {
		t.Fatalf("current=%+v quoted=%+v", current, quoted)
	}
}

func TestWsCollectInboundParts_mixed(t *testing.T) {
	t.Parallel()
	raw := `{
		"msgid": "2",
		"aibotid": "bot",
		"chattype": "group",
		"chatid": "g1",
		"from": {"userid": "u1"},
		"msgtype": "mixed",
		"mixed": {
			"msg_item": [
				{"msgtype": "text", "text": {"content": "see"}},
				{"msgtype": "image", "image": {"url": "https://i", "aeskey": "k"}}
			]
		}
	}`
	var body wsMsgCallbackBody
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatal(err)
	}
	current, quoted := wsCollectInboundParts(&body)
	if len(current.content) != 1 || current.content[0] != "see" || len(current.images) != 1 || current.images[0].URL != "https://i" || len(current.files) != 0 || len(quoted.content) != 0 {
		t.Fatalf("current=%+v quoted=%+v", current, quoted)
	}
}

func TestWsCollectInboundParts_fileWithNonEmptyMixedUsesTopLevelFile(t *testing.T) {
	t.Parallel()
	raw := `{
		"msgid": "3",
		"aibotid": "bot",
		"chattype": "single",
		"from": {"userid": "u1"},
		"msgtype": "file",
		"mixed": {
			"msg_item": [
				{"msgtype": "text", "text": {"content": "  "}}
			]
		},
		"file": {"url": "https://example.com/doc.pdf", "aeskey": "YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXo="}
	}`
	var body wsMsgCallbackBody
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatal(err)
	}
	current, quoted := wsCollectInboundParts(&body)
	if len(current.files) != 1 || current.files[0].URL != "https://example.com/doc.pdf" || len(current.images) != 0 || len(quoted.content) != 0 {
		t.Fatalf("current=%+v quoted=%+v", current, quoted)
	}
}

func TestWsCollectInboundParts_mixedContainsFile(t *testing.T) {
	t.Parallel()
	raw := `{
		"msgid": "4",
		"aibotid": "bot",
		"chattype": "group",
		"chatid": "g1",
		"from": {"userid": "u1"},
		"msgtype": "mixed",
		"mixed": {
			"msg_item": [
				{"msgtype": "text", "text": {"content": "see file"}},
				{"msgtype": "file", "file": {"url": "https://f", "aeskey": "k"}}
			]
		}
	}`
	var body wsMsgCallbackBody
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatal(err)
	}
	current, quoted := wsCollectInboundParts(&body)
	if len(current.content) != 1 || len(current.images) != 0 || len(current.files) != 1 || current.files[0].URL != "https://f" || len(quoted.content) != 0 {
		t.Fatalf("current=%+v quoted=%+v", current, quoted)
	}
}

func TestWsCollectInboundParts_SeparatesQuotedMixedContent(t *testing.T) {
	t.Parallel()
	raw := `{
		"msgid": "5",
		"msgtype": "mixed",
		"mixed": {"msg_item": [
			{"msgtype": "text", "text": {"content": "new instruction"}},
			{"msgtype": "file", "file": {"url": "https://current-file", "aeskey": "current-key"}}
		]},
		"quote": {"msgtype": "mixed", "mixed": {"msg_item": [
			{"msgtype": "text", "text": {"content": "quoted text"}},
			{"msgtype": "image", "image": {"url": "https://quoted-image", "aeskey": "image-key"}},
			{"msgtype": "file", "file": {"url": "https://quoted-file", "aeskey": "file-key"}}
		]}}
	}`
	var body wsMsgCallbackBody
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatal(err)
	}

	current, quoted := wsCollectInboundParts(&body)
	if got, want := strings.Join(current.content, "\n"), "new instruction"; got != want {
		t.Fatalf("current content = %q, want %q", got, want)
	}
	if len(current.files) != 1 || current.files[0].URL != "https://current-file" {
		t.Fatalf("current files = %+v", current.files)
	}
	if got, want := strings.Join(quoted.content, "\n"), "quoted text\n[image]\n[file]"; got != want {
		t.Fatalf("quoted content = %q, want %q", got, want)
	}
	if len(quoted.images) != 1 || quoted.images[0].URL != "https://quoted-image" || len(quoted.files) != 1 || quoted.files[0].URL != "https://quoted-file" {
		t.Fatalf("quoted media = %+v %+v", quoted.images, quoted.files)
	}
	if got, want := formatWSQuotedContent(quoted), "[Quoted message]:\nquoted text\n[image]\n[file]\n\n"; got != want {
		t.Fatalf("quoted context = %q, want %q", got, want)
	}
}

func TestDeliverWSMediaInbound_QuotedAttachmentsPrecedeCurrentAttachments(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/quoted":
			w.Header().Set("Content-Disposition", `attachment; filename="quoted.png"`)
			_, _ = w.Write([]byte("quoted image"))
		case "/current":
			w.Header().Set("Content-Disposition", `attachment; filename="current.png"`)
			_, _ = w.Write([]byte("current image"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p, captured := newCapturedWSPlatform()
	body := &wsMsgCallbackBody{
		MsgID: "quoted-media", AibotID: "bot", CreateTime: 1793354400,
		Quote: &wsQuoteBlock{MsgType: "image"},
	}
	p.deliverWSMediaInbound(
		body,
		"wecom:chat:user",
		"",
		wsReplyContext{},
		wsInboundParts{content: []string{"inspect this"}, images: []wsMediaRef{{URL: srv.URL + "/current"}}},
		wsInboundParts{content: []string{"[image]"}, images: []wsMediaRef{{URL: srv.URL + "/quoted"}}},
		false,
	)

	msg := <-captured
	if msg.Content != "inspect this" {
		t.Fatalf("Content = %q", msg.Content)
	}
	if !strings.HasSuffix(msg.ExtraContent, "[Quoted message]:\n[image]\n\n") || !strings.Contains(msg.ExtraContent, "quoted_message_sent_at: unavailable") {
		t.Fatalf("quoted context or original-time availability missing: %q", msg.ExtraContent)
	}
	if got := contextTimestamp(t, msg.ExtraContent, "current_message_sent_at"); !got.Equal(time.Date(2026, 10, 30, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("media callback timestamp changed: %v", got)
	}
	if len(msg.Images) != 2 || string(msg.Images[0].Data) != "quoted image" || string(msg.Images[1].Data) != "current image" {
		t.Fatalf("image order = %#v", msg.Images)
	}
}

func TestPrepareWSMediaInbound_QuotedDownloadFailureKeepsContextMarker(t *testing.T) {
	t.Parallel()
	p, _ := newCapturedWSPlatform()
	body := &wsMsgCallbackBody{MsgID: "quoted-media-failure"}
	msg, failed := p.prepareWSMediaInbound(
		body,
		"wecom:chat:user",
		"",
		wsReplyContext{},
		wsInboundParts{content: []string{"what is this?"}},
		wsInboundParts{content: []string{"[image]"}, images: []wsMediaRef{{URL: "http://127.0.0.1:1/unavailable"}}},
		false,
	)

	if !failed || msg == nil {
		t.Fatal("missing attachment was not reported as a preparation failure")
	}
	if got, want := msg.ExtraContent, "[Quoted message]:\n[image]\n\n"; got != want {
		t.Fatalf("ExtraContent = %q, want %q", got, want)
	}
	if len(msg.Images) != 0 {
		t.Fatalf("Images = %#v, want no downloaded images", msg.Images)
	}
}

func TestDecodeWeComAESKey_URLSafeUnpadded(t *testing.T) {
	t.Parallel()
	want := make([]byte, 32)
	for i := range want {
		want[i] = byte(i + 1)
	}
	std := base64.StdEncoding.EncodeToString(want)
	us := strings.ReplaceAll(std, "+", "-")
	us = strings.ReplaceAll(us, "/", "_")
	us = strings.TrimRight(us, "=")

	got, err := decodeWeComAESKey(us)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) < 32 {
		t.Fatalf("len=%d", len(got))
	}
	got = got[:32]
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("byte %d: got %d want %d", i, got[i], want[i])
		}
	}
}

func TestDecodeWeComAESKey_hex64(t *testing.T) {
	t.Parallel()
	want := bytes.Repeat([]byte{0xab}, 32)
	hexStr := hex.EncodeToString(want)
	got, err := decodeWeComAESKey(hexStr)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("got %x want %x", got, want)
	}
}

func TestWecomDecryptFile_AES256CBC(t *testing.T) {
	t.Parallel()
	// 32-byte key; IV = first 16 bytes (WeCom scheme)
	key32 := []byte("0123456789abcdef0123456789abcdef")
	aesKeyB64 := base64.StdEncoding.EncodeToString(key32)
	plain := []byte("hello-wecom")

	padded := pkcs7PadBlock(plain, aes.BlockSize)
	block, _ := aes.NewCipher(key32)
	iv := key32[:aes.BlockSize]
	ct := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct, padded)

	out, err := wecomDecryptFile(ct, aesKeyB64)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, plain) {
		t.Fatalf("got %q want %q", out, plain)
	}
}

func pkcs7PadBlock(data []byte, blockSize int) []byte {
	pad := blockSize - len(data)%blockSize
	if pad == 0 {
		pad = blockSize
	}
	out := make([]byte, len(data)+pad)
	copy(out, data)
	for i := len(data); i < len(out); i++ {
		out[i] = byte(pad)
	}
	return out
}
