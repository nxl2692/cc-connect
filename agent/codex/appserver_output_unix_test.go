//go:build unix

package codex

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestFileTurn_OnlyOwnOutputsRemovedAfterAck(t *testing.T) {
	s := &appServerSession{workDir: t.TempDir()}
	start := func() *fileTurn {
		out, err := s.NewFileTurn()
		if err != nil {
			t.Fatal(err)
		}
		return out.(*fileTurn)
	}
	a, b := start(), start()
	defer b.Close()
	write := func(turn *fileTurn, name, data string) string {
		p := filepath.Join(turn.path, name)
		if err := os.WriteFile(p, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	path := write(a, "周报.xlsx", "new")
	other := write(b, "周报.xlsx", "other")
	tag := func(path string) string {
		return `:codex-file-citation{path="` + path + `" artifact_kind="workbook" purpose="output"}`
	}
	seen := 0
	text, sent, err := a.Finish("汇总\n"+tag(path)+tag(path), 10, func(file core.FileAttachment) error {
		seen++
		if file.FileName != "周报.xlsx" || string(file.Data) != "new" {
			t.Errorf("wrong file %q", file.FileName)
		}
		if _, err := os.Stat(path); err != nil {
			t.Error("deleted before ACK")
		}
		return nil
	})
	a.Close()
	if _, statErr := os.Stat(a.path); !os.IsNotExist(statErr) || !sent || seen != 1 || err != nil || text != "汇总" {
		t.Fatalf("delivery: %q %v %v count=%d", text, sent, err, seen)
	}
	c := start()
	if err := os.Symlink(other, filepath.Join(c.path, "link.xlsx")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(other, filepath.Join(c.path, "hard.xlsx")); err != nil {
		t.Fatal(err)
	}
	retain := write(c, "failed.pdf", "retry")
	write(c, "helper.py", "script")
	source := write(c, "input.csv", "input")
	write(c, "large.xlsx", strings.Repeat("x", 11))
	seen = 0
	text, sent, err = c.Finish("完成\n"+tag(other)+strings.Replace(tag(source), `purpose="output"`, `purpose="input"`, 1), 10, func(file core.FileAttachment) error {
		seen++
		if file.FileName != "failed.pdf" {
			t.Errorf("unexpected upload: %q", file.FileName)
		}
		return errors.New("no ACK")
	})
	c.Close()
	if text != "完成" || sent || seen != 1 || err == nil {
		t.Fatalf("failure: %q %v %v count=%d", text, sent, err, seen)
	}
	for _, p := range []string{other, retain} {
		if _, err := os.Stat(p); err != nil {
			t.Fatal(err)
		}
	}
}
