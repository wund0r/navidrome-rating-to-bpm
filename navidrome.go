package main

import (
	"context"
	"crypto/md5" // Subsonic token authentication requires MD5(password + salt).
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const syncClientName = "navidrome-rating-to-bpm-sync"

// A failed identity/scrobbling check must stop the entire run, not just one track.
type syncSafetyError struct{ error }

func unsafeSync(err error) error { return &syncSafetyError{err} }

type navidromeClient struct {
	base               *url.URL
	username, password string
	playerID           string
	http               *http.Client
}

func newNavidromeClient(rawURL, username, password, playerID string) (*navidromeClient, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("navidrome-url must be an http(s) server URL without credentials, query, or fragment")
	}
	return &navidromeClient{
		base: u, username: username, password: password, playerID: playerID,
		http: &http.Client{
			Timeout: 15 * time.Second,
			// Do not forward credentials or replay a submission through a redirect.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (c *navidromeClient) cookieName() string { return fmt.Sprintf("nd-player-%x", c.username) }

func (c *navidromeClient) request(ctx context.Context, endpoint string, params url.Values) (string, error) {
	if params == nil {
		params = make(url.Values)
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", fmt.Errorf("generate authentication salt: %w", err)
	}
	salt := hex.EncodeToString(random[:])
	token := md5.Sum([]byte(c.password + salt))
	params.Set("u", c.username)
	params.Set("t", hex.EncodeToString(token[:]))
	params.Set("s", salt)
	params.Set("v", "1.16.1")
	params.Set("c", syncClientName)
	params.Set("f", "json")
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + "/rest/" + endpoint
	u.RawPath = ""
	// Query parameters work with released Subsonic servers without requiring
	// the optional formPost extension. Never log the URL or transport's url.Error.
	u.RawQuery = params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), nil)
	if err != nil {
		return "", fmt.Errorf("construct Navidrome request")
	}
	req.Header.Set("User-Agent", syncClientName)
	if c.playerID != "" {
		req.AddCookie(&http.Cookie{Name: c.cookieName(), Value: c.playerID})
	}
	resp, err := c.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return "", fmt.Errorf("Navidrome %s request failed: %w", endpoint, err)
	}
	defer resp.Body.Close()
	var resolvedPlayer string
	for _, cookie := range resp.Cookies() {
		if cookie.Name == c.cookieName() {
			if resolvedPlayer != "" || cookie.Value == "" || (c.playerID != "" && cookie.Value != c.playerID) {
				return "", unsafeSync(fmt.Errorf("Navidrome returned an unexpected sync player"))
			}
			resolvedPlayer = cookie.Value
		}
	}
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("Navidrome %s returned HTTP %d", endpoint, resp.StatusCode)
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return "", unsafeSync(err)
		}
		return "", err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024+1))
	if err != nil || len(body) > 64*1024 {
		return "", fmt.Errorf("cannot read Navidrome %s response", endpoint)
	}
	var envelope struct {
		Response struct {
			Status string `json:"status"`
			Error  struct {
				Code int `json:"code"`
			} `json:"error"`
		} `json:"subsonic-response"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return "", fmt.Errorf("invalid JSON from Navidrome %s", endpoint)
	}
	if envelope.Response.Status != "ok" {
		code := envelope.Response.Error.Code
		if code == 40 {
			return "", unsafeSync(fmt.Errorf("Navidrome %s rejected authentication for user %q (Subsonic error 40); "+
				"check that -user-id selects the intended account and NAVIDROME_PASSWORD contains that account's password; "+
				"if both are correct, check Navidrome's server logs for throttling or authentication errors", endpoint, c.username))
		}
		err := fmt.Errorf("Navidrome %s failed (Subsonic error %d)", endpoint, code)
		if code >= 40 && code <= 50 {
			return "", unsafeSync(err)
		}
		return "", err
	}
	if resolvedPlayer == "" && (endpoint != "setRating" || c.playerID != "") {
		return "", unsafeSync(fmt.Errorf("Navidrome did not confirm the sync player's identity"))
	}
	return resolvedPlayer, nil
}

func (c *navidromeClient) ping(ctx context.Context) (string, error) {
	return c.request(ctx, "ping", nil)
}

func (c *navidromeClient) setRating(ctx context.Context, id string, stars int) error {
	_, err := c.request(ctx, "setRating", url.Values{"id": {id}, "rating": {strconv.Itoa(stars)}})
	return err
}

func (c *navidromeClient) submit(ctx context.Context, id string, ts time.Time) error {
	_, err := c.request(ctx, "scrobble", url.Values{
		"id": {id}, "time": {strconv.FormatInt(ts.UnixMilli(), 10)}, "submission": {"true"},
	})
	return err
}
