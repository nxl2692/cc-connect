package codex

import (
	"crypto/sha256"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/chenhg5/cc-connect/core"
)

// projectPrompts is shared by the project's agent, workspace agents and live
// sessions. A turn takes one immutable snapshot, even if reload races its ACK.
type projectPrompts struct {
	mu               sync.RWMutex
	current          promptVersion
	dataDir, project string
}

type promptVersion struct {
	text, hash string
}

func newProjectPrompts(dataDir, project, system, extra string) *projectPrompts {
	p := &projectPrompts{dataDir: dataDir, project: project}
	p.update(system, extra)
	return p
}

func (p *projectPrompts) update(system, extra string) {
	text := buildCodexPromptPreamble(system, extra)
	v := promptVersion{text: text, hash: fmt.Sprintf("%x", sha256.Sum256([]byte(text)))}
	p.mu.Lock()
	p.current = v
	p.mu.Unlock()
}

func (p *projectPrompts) snapshot() promptVersion {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.current
}

func (p *projectPrompts) path(threadID string) string {
	if p.dataDir == "" || threadID == "" || threadID == core.ContinueSession {
		return ""
	}
	key := sha256.Sum256([]byte(p.project + "\x00" + threadID))
	return filepath.Join(p.dataDir, "codex", "prompt-hashes", fmt.Sprintf("%x", key))
}

// One tracker per session. Its owner serializes normal sends. Steering a turn
// already in progress never changes which instructions that turn received.
type threadPrompts struct {
	project  *projectPrompts
	loaded   bool
	lastHash string
}

func (t *threadPrompts) prepare(threadID, prompt string) (string, string) {
	if t.project == nil {
		return prompt, ""
	}
	if !t.loaded {
		if path := t.project.path(threadID); path != "" {
			data, err := os.ReadFile(path)
			if err == nil {
				t.lastHash = strings.TrimSpace(string(data))
			} else if !os.IsNotExist(err) {
				slog.Warn("codex: cannot read prompt hash", "error", err)
			}
		}
		t.loaded = true
	}
	v := t.project.snapshot()
	if v.hash == t.lastHash || (v.text == "" && t.lastHash == "") {
		return prompt, ""
	}
	text := v.text
	if text == "" {
		text = "The previous cc-connect project instructions have been removed. Stop applying them."
	} else if threadID != "" {
		text = "These instructions replace all previous cc-connect project instructions.\n" + text
	}
	return prependCodexPromptPreamble(prompt, text), v.hash
}

func (t *threadPrompts) accepted(threadID, hash string) {
	if hash == "" {
		return
	}
	t.lastHash = hash
	if path := t.project.path(threadID); path != "" {
		if err := core.AtomicWriteFile(path, []byte(hash), 0o600); err != nil {
			slog.Warn("codex: cannot save prompt hash", "error", err)
		}
	}
}
