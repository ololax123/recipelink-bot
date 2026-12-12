package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Mealie imports every ingredient as one line of text. ParseIngredients asks Mealie's
// own ingredient parser to split each line into amount, unit, food and note, creates
// the foods and units Mealie doesn't know yet, and saves the result on the recipe.
//
// It returns how many lines it split and how many are still plain text afterwards. Lines
// the parser could not make a food out of, and lines that already have one, are left as
// they are.
func (m *mealieClient) ParseIngredients(slug string) (parsed, left int, err error) {
	recipeURL := cfg.MealieURL + "/api/recipes/" + url.PathEscape(slug)
	var recipe struct {
		RecipeIngredient []map[string]any `json:"recipeIngredient"`
	}
	if err := doReq(httpClient, "GET", recipeURL, m.headers(), nil, &recipe); err != nil {
		return 0, 0, err
	}
	ings := recipe.RecipeIngredient

	var idx []int
	var texts []string
	for i, ing := range ings {
		if isSet(ing["food"]) {
			continue // already split, by hand or by an earlier run
		}
		if t := ingredientText(ing); t != "" {
			idx = append(idx, i)
			texts = append(texts, t)
		}
	}
	left = len(texts)
	if left == 0 {
		return 0, 0, nil
	}

	body, _ := json.Marshal(map[string]any{"parser": cfg.IngredientParser, "ingredients": texts})
	var out []struct {
		Ingredient map[string]any `json:"ingredient"`
	}
	if err := doReq(importClient, "POST", cfg.MealieURL+"/api/parser/ingredients", m.headers(), bytes.NewReader(body), &out); err != nil {
		return 0, left, fmt.Errorf("parser: %w", err)
	}
	if len(out) != len(texts) {
		return 0, left, fmt.Errorf("parser returned %d ingredients for %d lines", len(out), len(texts))
	}

	made := map[string]map[string]any{} // foods and units created in this run, by kind and name
	for n, p := range out {
		food, err := m.ensure("foods", p.Ingredient["food"], made)
		if err != nil {
			return 0, left, err
		}
		if food == nil {
			continue // the parser found no food in this line: leave it as text
		}
		unit, err := m.ensure("units", p.Ingredient["unit"], made)
		if err != nil {
			return 0, left, err
		}
		ing := ings[idx[n]]
		ing["food"] = food
		ing["unit"] = unit // nil when the line has none ("3 eggs")
		ing["quantity"] = p.Ingredient["quantity"]
		ing["note"] = keepRange(texts[n], p.Ingredient["note"])
		ing["originalText"] = texts[n]
		ing["display"] = "" // Mealie writes it again from the fields
		parsed++
	}
	if parsed == 0 {
		return 0, left, nil
	}

	patch, _ := json.Marshal(map[string]any{"recipeIngredient": ings})
	if err := doReq(httpClient, "PATCH", recipeURL, m.headers(), bytes.NewReader(patch), nil); err != nil {
		return 0, left, fmt.Errorf("saving: %w", err)
	}
	return parsed, left - parsed, nil
}

// An amount given as a range ("½–1 tsp", "2 to 3 cloves"). Mealie stores one number, and
// its parser keeps the lower one and drops the rest.
var rangeRe = regexp.MustCompile(`^[^\d½⅓⅔¼¾⅛⅜⅝⅞]{0,20}([\d½⅓⅔¼¾⅛⅜⅝⅞][\d.,/ ½⅓⅔¼¾⅛⅜⅝⅞]*?\s*(?:–|—|-|\bto\b)\s*[\d½⅓⅔¼¾⅛⅜⅝⅞][\d.,/½⅓⅔¼¾⅛⅜⅝⅞]*)`)

// keepRange puts a range from the original line in front of the note, so "½–1 tsp garlic
// powder" does not silently become half a teaspoon.
func keepRange(line string, note any) string {
	n, _ := note.(string)
	n = strings.TrimSpace(n)
	m := rangeRe.FindStringSubmatch(line)
	if m == nil || strings.Contains(n, m[1]) {
		return n
	}
	return strings.TrimSpace("(" + strings.TrimSpace(m[1]) + ") " + n)
}

// ingredientText is the line as it was imported.
func ingredientText(ing map[string]any) string {
	for _, k := range []string{"originalText", "note", "display"} {
		if s, _ := ing[k].(string); strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func isSet(v any) bool {
	m, ok := v.(map[string]any)
	return ok && len(m) > 0
}

// ensure returns the food or unit the parser named, as Mealie stores it. The parser has
// already matched it against the existing ones; one without an id is new and is created.
// nil means the parser named none.
func (m *mealieClient) ensure(kind string, v any, made map[string]map[string]any) (map[string]any, error) {
	item, ok := v.(map[string]any)
	if !ok {
		return nil, nil
	}
	name, _ := item["name"].(string)
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, nil
	}
	if id, _ := item["id"].(string); id != "" {
		return item, nil
	}
	key := kind + "/" + strings.ToLower(name)
	if got, ok := made[key]; ok {
		return got, nil
	}
	body, _ := json.Marshal(map[string]any{"name": name})
	var created map[string]any
	if err := doReq(httpClient, "POST", cfg.MealieURL+"/api/"+kind, m.headers(), bytes.NewReader(body), &created); err != nil {
		return nil, fmt.Errorf("creating %s %q: %w", strings.TrimSuffix(kind, "s"), name, err)
	}
	made[key] = created
	return created, nil
}

// ParseAll runs ParseIngredients over every recipe in Mealie. It returns how many recipes
// it changed, how many lines it split in them, and how many recipes failed. Recipes that
// are already split cost one read and nothing else, so it can be run again.
func (m *mealieClient) ParseAll() (recipes, lines, failed int, err error) {
	var slugs []string
	for page := 1; ; page++ {
		var list struct {
			TotalPages int `json:"totalPages"`
			Items      []struct {
				Slug string `json:"slug"`
			} `json:"items"`
		}
		u := cfg.MealieURL + "/api/recipes?perPage=100&page=" + strconv.Itoa(page)
		if err := doReq(httpClient, "GET", u, m.headers(), nil, &list); err != nil {
			return 0, 0, 0, err
		}
		for _, it := range list.Items {
			slugs = append(slugs, it.Slug)
		}
		if page >= list.TotalPages || len(list.Items) == 0 {
			break
		}
	}
	for _, slug := range slugs {
		parsed, _, err := m.ParseIngredients(slug)
		switch {
		case err != nil:
			log.Printf("%s: ingredients not split: %v", slug, err)
			failed++
		case parsed > 0:
			log.Printf("%s: %d ingredients split", slug, parsed)
			recipes++
			lines += parsed
		}
	}
	return recipes, lines, failed, nil
}

// parseFn and parseAllFn are variables so tests can replace Mealie.
var (
	parseFn    = func(slug string) (int, int, error) { return mealie.ParseIngredients(slug) }
	parseAllFn = func() (int, int, int, error) { return mealie.ParseAll() }
)
