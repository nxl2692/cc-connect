package wecom

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

type wecomAPIError int

func (e wecomAPIError) Error() string { return fmt.Sprintf("WeCom API error %d", e) }

type wecomAPIStatus struct {
	ErrCode int `json:"errcode"`
}

func (s wecomAPIStatus) err() error {
	if s.ErrCode != 0 {
		return wecomAPIError(s.ErrCode)
	}
	return nil
}

func (p *wecomAPI) requestJSON(ctx context.Context, path string, query url.Values, payload any, result any) error {
	method := http.MethodGet
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("wecom: encode %s request: %w", path, err)
		}
		body = bytes.NewReader(data)
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, p.wecomAPIURL(path, query), body)
	if err != nil {
		return fmt.Errorf("wecom: cannot create %s request", path)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.apiClient.Do(req)
	if err != nil {
		// HTTP client errors include the full URL, which carries credentials.
		var requestErr *url.Error
		if errors.As(err, &requestErr) {
			err = requestErr.Err
		}
		return fmt.Errorf("wecom: request %s: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("wecom: %s returned HTTP %d", path, resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(result); err != nil {
		return fmt.Errorf("wecom: decode %s response: %w", path, err)
	}
	return nil
}

func (p *wecomAPI) memberName(ctx context.Context, token, userID string) (string, error) {
	var result struct {
		wecomAPIStatus
		Name string `json:"name"`
	}
	err := p.requestJSON(ctx, "/cgi-bin/user/get", url.Values{
		"access_token": {token},
		"userid":       {userID},
	}, nil, &result)
	if err != nil {
		return "", err
	}
	return result.Name, result.err()
}

func (p *wecomAPI) memberAccount(ctx context.Context, token, openID string) (string, error) {
	var result struct {
		wecomAPIStatus
		Users []struct {
			OpenID string `json:"open_userid"`
			UserID string `json:"userid"`
		} `json:"userid_list"`
	}
	err := p.requestJSON(ctx, "/cgi-bin/batch/openuserid_to_userid", url.Values{
		"access_token": {token},
	}, map[string][]string{"open_userid_list": {openID}}, &result)
	if err != nil {
		return "", err
	}
	if err := result.err(); err != nil {
		return "", err
	}
	for _, user := range result.Users {
		if user.OpenID == openID {
			return user.UserID, nil
		}
	}
	return "", nil
}

func (p *wecomAPI) invalidateAccessToken() {
	p.tokenCache.mu.Lock()
	p.tokenCache.token = ""
	p.tokenCache.mu.Unlock()
}
