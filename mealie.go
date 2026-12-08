package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Mealie's own placeholder when a page had no readable recipe and it fell back to
// the page's preview tags.
const noInstructions = "Could not detect instructions"

type httpError struct {
	Code   int
	Detail string
}

func (e *httpError) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("HTTP %d: %s", e.Code, e.Detail)
	}
	return fmt.Sprintf("HTTP %d", e.Code)
}

// Short timeout for Signal and small Mealie calls; an import can wait for a video
// download, a transcription and several AI calls.
var (
	httpClient   = &http.Client{Timeout: 30 * time.Second}
	importClient = &http.Client{Timeout: 15 * time.Minute}
)

func doReq(c *http.Client, method, u string, headers map[string]string, body io.Reader, out any) error {
	req, err := http.NewRequest(method, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "recipelink-bot/1.0")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &httpError{resp.StatusCode, errorDetail(b)}
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// doJSON is what the Signal transports use.
func doJSON(method, u string, headers map[string]string, body io.Reader, out any) error {
	return doReq(httpClient, method, u, headers, body, out)
}

// errorDetail picks the readable part out of Mealie's error bodies:
// {"detail": "..."} or {"detail": {"message": "..."}}.
func errorDetail(b []byte) string {
	var v struct {
		Detail json.RawMessage `json:"detail"`
	}
	if json.Unmarshal(b, &v) != nil || len(v.Detail) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(v.Detail, &s) == nil {
		return s
	}
	var m struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(v.Detail, &m) == nil {
		return m.Message
	}
	return ""
}

type Recipe struct {
	Slug       string
	Name       string
	URL        string
	Incomplete bool // Mealie saved something, but found no instructions
}

type mealieClient struct {
	mu        sync.Mutex
	groupSlug string
}

var mealie = &mealieClient{}

func (m *mealieClient) headers() map[string]string {
	return map[string]string{"Authorization": "Bearer " + cfg.MealieToken, "Content-Type": "application/json"}
}

// checkLogin verifies the token and learns the group slug recipe links need.
func (m *mealieClient) checkLogin() error {
	var self struct {
		GroupSlug string `json:"groupSlug"`
	}
	if err := doReq(httpClient, "GET", cfg.MealieURL+"/api/users/self", m.headers(), nil, &self); err != nil {
		return err
	}
	if self.GroupSlug == "" {
		return errors.New("Mealie did not say which group the token belongs to")
	}
	m.mu.Lock()
	m.groupSlug = self.GroupSlug
	m.mu.Unlock()
	return nil
}

func (m *mealieClient) group() (string, error) {
	m.mu.Lock()
	g := m.groupSlug
	m.mu.Unlock()
	if g != "" {
		return g, nil
	}
	if err := m.checkLogin(); err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.groupSlug, nil
}

// Import asks Mealie to create a recipe from a link and reports what it made.
func (m *mealieClient) Import(link string) (*Recipe, error) {
	group, err := m.group()
	if err != nil {
		return nil, fmt.Errorf("Mealie login: %w", err)
	}
	body, _ := json.Marshal(map[string]any{
		"url": link, "includeTags": cfg.IncludeTags, "includeCategories": cfg.IncludeTags,
	})
	var slug string
	if err := doReq(importClient, "POST", cfg.MealieURL+"/api/recipes/create/url", m.headers(), bytes.NewReader(body), &slug); err != nil {
		return nil, err
	}
	r := &Recipe{Slug: slug, Name: slug, URL: cfg.MealieURL + "/g/" + url.PathEscape(group) + "/r/" + url.PathEscape(slug)}

	var got struct {
		Name               string `json:"name"`
		RecipeInstructions []struct {
			Text string `json:"text"`
		} `json:"recipeInstructions"`
	}
	if err := doReq(httpClient, "GET", cfg.MealieURL+"/api/recipes/"+url.PathEscape(slug), m.headers(), nil, &got); err != nil {
		return r, nil // imported; only the details are unknown
	}
	if got.Name != "" {
		r.Name = got.Name
	}
	ins := got.RecipeInstructions
	r.Incomplete = len(ins) == 0 || (len(ins) == 1 && strings.EqualFold(strings.TrimSpace(ins[0].Text), noInstructions))
	return r, nil
}

// importFn is a variable so tests can replace Mealie.
var importFn = func(link string) (*Recipe, error) { return mealie.Import(link) }
