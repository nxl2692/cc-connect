//go:build unix

package codex

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/chenhg5/cc-connect/core"
)

// Pin the new directory before the model sees its name. Only its direct,
// regular files are deliverable. Never resolve file references from chat.
type fileTurn struct {
	session     *appServerSession
	parent, dir *os.Root
	name, path  string
}

func (s *appServerSession) NewFileTurn() (core.GeneratedFileTurn, error) {
	work := s.GetWorkDir()
	if work == "" || appServerListenURL(s.url) != "" {
		return nil, errors.New("local agent workspace required")
	}
	base, err := filepath.Abs(filepath.Join(work, "outputs"))
	if err != nil {
		return nil, err
	}
	if err := os.Mkdir(base, 0700); err != nil && !os.IsExist(err) {
		return nil, err
	}
	if fi, err := os.Lstat(base); err != nil || !fi.IsDir() {
		return nil, errors.New("invalid outputs directory")
	}
	parent, err := os.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	name := "cc-" + rand.Text()
	if err := parent.Mkdir(name, 0700); err != nil {
		parent.Close()
		return nil, err
	}
	dir, err := parent.OpenRoot(name)
	if err != nil {
		parent.Close()
		return nil, err
	}
	return &fileTurn{session: s, parent: parent, dir: dir, name: name, path: filepath.Join(base, name)}, nil
}

func (t *fileTurn) Send(prompt, messageID string, images []core.ImageAttachment, files []core.FileAttachment) error {
	instructions := fmt.Sprintf("This turn's delivery directory is %q. If you generate any finished files for the user, including optional reports, write each final file directly inside this directory, even when a tool suggests another output path. Keep scripts, drafts, inputs and intermediate files elsewhere. Never copy unrelated files or earlier turns' files into it. The bridge sends the finished files to the originating chat and removes acknowledged copies automatically. Do not use another send command, include local paths, or claim delivery. Give a short text answer. If file citations are required, cite only this turn's deliverables.", t.path)
	return t.session.sendWithContext(prompt, messageID, images, files, instructions)
}

func (t *fileTurn) Close() {
	defer t.parent.Close()
	defer t.dir.Close()
	// Remove an empty directory only. Retain any unconfirmed output.
	if t.sameDirectory() {
		_ = t.parent.Remove(t.name)
	}
}

func (t *fileTurn) sameDirectory() bool {
	here, err := t.dir.Stat(".")
	if err != nil {
		return false
	}
	entry, err := t.parent.Lstat(t.name)
	return err == nil && os.SameFile(here, entry)
}

var (
	outputCitation = regexp.MustCompile(`::?codex-file-citation\{[^}\r\n]*\}`)
	outputPath     = regexp.MustCompile(`\bpath="([^"]+)"`)
)

func (t *fileTurn) Finish(text string, limit int64, send func(core.FileAttachment) error) (string, bool, error) {
	// A citation is display markup, never an instruction to open a path.
	original := text
	mentioned := map[string]bool{}
	inputs := map[string]bool{}
	text = outputCitation.ReplaceAllStringFunc(text, func(tag string) string {
		if match := outputPath.FindStringSubmatch(tag); match != nil {
			path := filepath.Clean(match[1])
			if strings.Contains(tag, `purpose="input"`) {
				inputs[path] = true
			} else {
				mentioned[path] = true
			}
		}
		return ""
	})
	text = strings.ReplaceAll(text, "sandbox:"+t.path+"/", "")
	text = strings.ReplaceAll(text, t.path+"/", "")
	if text != original {
		text = strings.TrimSpace(text)
	}
	if !t.sameDirectory() {
		return text, false, errors.New("turn output directory moved")
	}
	d, err := t.dir.Open(".")
	if err != nil {
		return text, false, err
	}
	defer d.Close()
	entries, err := d.ReadDir(33)
	if err != nil && !errors.Is(err, io.EOF) {
		return text, false, err
	}
	if len(entries) > 32 {
		return text, false, errors.New("too many turn outputs")
	}
	var failed error
	sent := false
	for _, entry := range entries {
		name := entry.Name()
		path := filepath.Join(t.path, name)
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "~$") || inputs[path] {
			continue
		}
		// Treat typical generation helpers as scratch unless explicitly
		// marked as a deliverable in this directory.
		if !mentioned[path] && (entry.IsDir() || name == "node_modules" || scratchFile(name)) {
			continue
		}
		if err := t.deliver(name, limit, send); err != nil {
			failed = err
			continue
		}
		delete(mentioned, path)
		sent = true
	}
	if failed == nil && len(mentioned) > 0 {
		failed = errors.New("file citation outside current deliverables or missing")
	}
	return text, sent, failed
}

func scratchFile(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".py", ".js", ".mjs", ".cjs", ".ts", ".sh", ".log", ".tmp", ".part", ".bak", ".lock":
		return true
	}
	return name == "package.json" || name == "package-lock.json"
}

func (t *fileTurn) deliver(name string, limit int64, send func(core.FileAttachment) error) error {
	info, err := t.dir.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > limit || strings.ContainsAny(name, "\n\r\\") {
		return errors.New("invalid or oversized deliverable")
	}
	f, err := t.dir.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || !opened.Mode().IsRegular() || opened.Sys().(*syscall.Stat_t).Nlink != 1 {
		return errors.New("linked or replaced deliverable")
	}
	data, err := io.ReadAll(io.LimitReader(f, info.Size()+1))
	if err != nil || int64(len(data)) != info.Size() {
		return errors.New("incomplete deliverable")
	}
	unchanged := func() bool {
		fi, err := t.dir.Lstat(name)
		return err == nil && os.SameFile(opened, fi) && fi.Size() == info.Size() && fi.ModTime().Equal(info.ModTime()) && fi.Sys().(*syscall.Stat_t).Nlink == 1
	}
	if !unchanged() {
		return errors.New("deliverable changed during read")
	}
	if err := send(core.FileAttachment{FileName: name, Data: data}); err != nil {
		return err
	}
	if unchanged() {
		if err := t.dir.Remove(name); err != nil {
			slog.Warn("could not remove confirmed output", "error", err)
		}
	}
	return nil
}
