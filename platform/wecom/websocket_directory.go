package wecom

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	wsDirectoryTimeout   = 3 * time.Second
	wsDirectoryIPBackoff = 30 * time.Second
)

type wsDirectoryMember struct {
	UserID string `json:"userid"`
	Name   string `json:"name,omitempty"`
}

type wsMemberDirectory struct {
	api        *wecomAPI
	cacheDir   string
	lookup     chan struct{} // serializes cache misses and protects retryAfter
	retryAfter time.Time
}

func newWSMemberDirectory(opts map[string]any, botID string) (*wsMemberDirectory, error) {
	corpID, _ := opts["directory_corp_id"].(string)
	secretFile, _ := opts["directory_secret_file"].(string)
	corpID = strings.TrimSpace(corpID)
	if corpID == "" {
		if secretFile != "" {
			return nil, fmt.Errorf("wecom-ws: directory_corp_id is required with directory_secret_file")
		}
		return nil, nil
	}
	dataDir, _ := opts["cc_data_dir"].(string)
	if dataDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("wecom-ws: locate directory cache: %w", err)
		}
		dataDir = filepath.Join(home, ".cc-connect")
	}
	scope := sha256.Sum256([]byte(corpID + "\x00" + botID))
	directory := &wsMemberDirectory{
		cacheDir: filepath.Join(dataDir, "wecom", "members", fmt.Sprintf("%x", scope)),
		lookup:   make(chan struct{}, 1),
	}
	if secretFile == "" {
		return directory, nil
	}
	raw, err := os.ReadFile(secretFile)
	if err != nil {
		slog.Warn("wecom-ws: cannot read directory credential, using cached members", "error", err)
		return directory, nil
	}
	secret := strings.TrimSpace(string(raw))
	if secret == "" {
		slog.Warn("wecom-ws: directory credential is empty, using cached members")
		return directory, nil
	}
	directory.api = &wecomAPI{
		corpID:     corpID,
		corpSecret: secret,
		apiClient: &http.Client{
			Transport: &http.Transport{
				MaxIdleConnsPerHost: 1,
				IdleConnTimeout:     30 * time.Second,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	return directory, nil
}

func (d *wsMemberDirectory) displayName(ctx context.Context, originalID string) string {
	if d == nil || originalID == "" {
		return originalID
	}
	hash := sha256.Sum256([]byte(originalID))
	path := filepath.Join(d.cacheDir, fmt.Sprintf("%x.json", hash))
	cached := readWSDirectoryMember(path)
	if cached.Name != "" || d.api == nil {
		return cached.displayName(originalID)
	}

	ctx, cancel := context.WithTimeout(ctx, wsDirectoryTimeout)
	defer cancel()
	select {
	case d.lookup <- struct{}{}:
		defer func() { <-d.lookup }()
	case <-ctx.Done():
		return cached.displayName(originalID)
	}
	cached = readWSDirectoryMember(path)
	if cached.Name != "" || time.Now().Before(d.retryAfter) || ctx.Err() != nil {
		return cached.displayName(originalID)
	}

	member, err := d.lookupMember(ctx, originalID, cached)
	if errors.Is(err, wecomAPIError(40014)) || errors.Is(err, wecomAPIError(42001)) {
		d.api.invalidateAccessToken()
		member, err = d.lookupMember(ctx, originalID, member)
	}
	if errors.Is(err, wecomAPIError(60020)) {
		d.retryAfter = time.Now().Add(wsDirectoryIPBackoff)
		slog.Warn("wecom-ws: directory API rejected the current IP, using cached members", "error", err)
	} else if err != nil {
		slog.Debug("wecom-ws: member lookup failed", "error", err)
	}
	if member.UserID != "" && member != cached {
		if err := writeWSDirectoryMember(path, member); err != nil {
			slog.Warn("wecom-ws: cannot save directory cache", "error", err)
		}
	}
	return member.displayName(originalID)
}

func (d *wsMemberDirectory) lookupMember(ctx context.Context, originalID string, member wsDirectoryMember) (wsDirectoryMember, error) {
	token, err := d.api.getAccessToken(ctx)
	if err != nil {
		return member, err
	}
	if member.UserID == "" {
		member.UserID, err = d.api.memberAccount(ctx, token, originalID)
		if err != nil {
			return member, err
		}
	}
	account := member.UserID
	if account == "" {
		// A robot created by a super administrator can receive a plain UserID.
		account = originalID
	}
	name, err := d.api.memberName(ctx, token, account)
	if err == nil {
		member.UserID = account
		member.Name = strings.TrimSpace(name)
	}
	return member, err
}

func (m wsDirectoryMember) displayName(fallback string) string {
	if m.Name != "" {
		return m.Name
	}
	if m.UserID != "" {
		return m.UserID
	}
	return fallback
}

func readWSDirectoryMember(path string) wsDirectoryMember {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return wsDirectoryMember{}
	}
	var member wsDirectoryMember
	if err == nil {
		err = json.Unmarshal(data, &member)
	}
	if err != nil {
		slog.Warn("wecom-ws: cannot load cached member", "error", err)
		return wsDirectoryMember{}
	}
	return member
}

func writeWSDirectoryMember(path string, member wsDirectoryMember) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// Create the temporary record beside the destination so rename is atomic
	// even when data_dir is on another volume.
	file, err := os.CreateTemp(dir, ".member-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(member)
	if err == nil {
		err = file.Sync()
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
