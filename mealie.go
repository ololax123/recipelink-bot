package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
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
	Slug        string
	Name        string
	URL         string
	Incomplete  bool // Mealie saved something, but found no instructions
	AI          bool // the normal importer failed, so Mealie's AI importer made this
	Frames      bool // made from pictures grabbed out of the video
	Ingredients int  // how many ingredient lines Mealie found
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

// Import asks Mealie to create a recipe from a link and reports what it made. It
// tries up to three things, stopping early only when the recipe has steps:
//
//  1. Mealie's normal importer;
//  2. Mealie's AI import with the link (this also listens to a video);
//  3. for videos, the AI import with frames grabbed from the downloaded video, which
//     reads recipes that are only shown as text on the screen.
//
// The best result is kept and the bot's own weaker attempts are removed, so there is
// one recipe, not several.
func (m *mealieClient) Import(link string) (*Recipe, error) {
	group, err := m.group()
	if err != nil {
		return nil, fmt.Errorf("Mealie login: %w", err)
	}
	rec, err := m.importURL(group, link)
	if !cfg.AIFallback || !worthAI(rec, err) {
		return rec, err
	}
	var tried []*Recipe
	if rec != nil {
		tried = append(tried, rec)
	}

	log.Printf("%s -> normal import found no recipe, trying AI", link)
	ai, aiErr := m.importAI(group, link, nil)
	if aiErr != nil {
		log.Printf("%s -> AI import failed too: %v", link, aiErr)
	} else {
		tried = append(tried, ai)
	}

	if cfg.FrameFallback && (aiErr != nil || ai.Incomplete) && haveVideoTools() {
		log.Printf("%s -> AI found no steps, trying frames from the video", link)
		if frames, ferr := grabFrames(link); ferr != nil {
			log.Printf("%s -> no video frames: %v", link, ferr)
		} else if fr, e := m.importAI(group, link, frames); e != nil {
			log.Printf("%s -> frame import failed: %v", link, e)
		} else {
			fr.Frames = true
			tried = append(tried, fr)
		}
	}

	best := pickBest(tried)
	if best == nil {
		return rec, err // report what the normal import said
	}
	for _, r := range tried {
		if r != best && r.Slug != best.Slug {
			m.deleteRecipe(r.Slug) // the bot's own weaker attempt, made moments ago
		}
	}
	return best, nil
}

// pickBest prefers a recipe with steps, then the one with most ingredients; on a tie
// the earlier attempt wins.
func pickBest(rs []*Recipe) *Recipe {
	var best *Recipe
	bestScore := -1
	for _, r := range rs {
		score := r.Ingredients
		if !r.Incomplete {
			score += 1000
		}
		if score > bestScore {
			best, bestScore = r, score
		}
	}
	return best
}

// worthAI: the normal importer saved an empty recipe, or Mealie said it could not
// read the source. Not worth trying when the token is refused, Mealie is rate
// limiting or unreachable: the AI importer would fail the same way.
func worthAI(rec *Recipe, err error) bool {
	if err == nil {
		return rec.Incomplete
	}
	var he *httpError
	if !errors.As(err, &he) {
		return false
	}
	return he.Code != 401 && he.Code != 403 && he.Code != 429
}

func (m *mealieClient) importURL(group, link string) (*Recipe, error) {
	body, _ := json.Marshal(map[string]any{
		"url": link, "includeTags": cfg.IncludeTags, "includeCategories": cfg.IncludeTags,
	})
	var slug string
	if err := doReq(importClient, "POST", cfg.MealieURL+"/api/recipes/create/url", m.headers(), bytes.NewReader(body), &slug); err != nil {
		return nil, err
	}
	return m.describe(group, slug), nil
}

// importAI is Mealie's "Import with AI": the link is read (a video is transcribed),
// together with any pictures, and an AI model turns what it finds into a recipe.
func (m *mealieClient) importAI(group, link string, images []frame) (*Recipe, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	w.WriteField("url", link)
	w.WriteField("createNewOrganizers", fmt.Sprint(cfg.IncludeTags))
	for _, f := range images {
		part, err := w.CreateFormFile("images", f.Name)
		if err != nil {
			return nil, err
		}
		part.Write(f.Data)
	}
	w.Close()
	h := m.headers()
	h["Content-Type"] = w.FormDataContentType()
	var slug string
	if err := doReq(importClient, "POST", cfg.MealieURL+"/api/recipes/create/ai", h, &buf, &slug); err != nil {
		return nil, err
	}
	r := m.describe(group, slug)
	r.AI = true
	return r, nil
}

// describe builds the Recipe for a slug, reading its name and whether it has any
// instructions. If the details cannot be read the recipe still exists.
func (m *mealieClient) describe(group, slug string) *Recipe {
	r := &Recipe{Slug: slug, Name: slug, URL: cfg.MealieURL + "/g/" + url.PathEscape(group) + "/r/" + url.PathEscape(slug)}
	var got struct {
		Name               string            `json:"name"`
		RecipeIngredient   []json.RawMessage `json:"recipeIngredient"`
		RecipeInstructions []struct {
			Text string `json:"text"`
		} `json:"recipeInstructions"`
	}
	if err := doReq(httpClient, "GET", cfg.MealieURL+"/api/recipes/"+url.PathEscape(slug), m.headers(), nil, &got); err != nil {
		return r
	}
	if got.Name != "" {
		r.Name = got.Name
	}
	r.Ingredients = len(got.RecipeIngredient)
	ins := got.RecipeInstructions
	r.Incomplete = len(ins) == 0 || (len(ins) == 1 && strings.EqualFold(strings.TrimSpace(ins[0].Text), noInstructions))
	return r
}

func (m *mealieClient) deleteRecipe(slug string) {
	if err := doReq(httpClient, "DELETE", cfg.MealieURL+"/api/recipes/"+url.PathEscape(slug), m.headers(), nil, nil); err != nil {
		log.Printf("could not delete leftover recipe %s: %v", slug, err)
	}
}

// importFn is a variable so tests can replace Mealie.
var importFn = func(link string) (*Recipe, error) { return mealie.Import(link) }
