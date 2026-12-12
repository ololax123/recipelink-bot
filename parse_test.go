package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A fake Mealie that knows the unit "gram" and no foods. The parser splits a line when it
// starts with a number; a line named "Topping" gets no food.
type parseMealie struct {
	srv       *httptest.Server
	recipe    string
	patched   []map[string]any
	created   []string
	parserReq map[string]any
	parseCode int
}

func newParseMealie(t *testing.T, recipe string) *parseMealie {
	t.Helper()
	f := &parseMealie{recipe: recipe, parseCode: 200}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/recipes/bread" && r.Method == "GET":
			w.Write([]byte(f.recipe))
		case r.URL.Path == "/api/recipes/bread" && r.Method == "PATCH":
			var b struct {
				RecipeIngredient []map[string]any `json:"recipeIngredient"`
			}
			json.NewDecoder(r.Body).Decode(&b)
			f.patched = b.RecipeIngredient
			w.Write([]byte(`{}`))
		case r.URL.Path == "/api/parser/ingredients":
			json.NewDecoder(r.Body).Decode(&f.parserReq)
			if f.parseCode != 200 {
				w.WriteHeader(f.parseCode)
				w.Write([]byte(`{"detail":"No AI provider is configured"}`))
				return
			}
			var out []map[string]any
			for _, l := range f.parserReq["ingredients"].([]any) {
				switch line := l.(string); {
				case strings.HasPrefix(line, "432 g water"):
					out = append(out, map[string]any{"input": line, "ingredient": map[string]any{
						"quantity": 432.0, "unit": map[string]any{"id": "u-gram", "name": "gram"},
						"food": map[string]any{"name": "water"}, "note": "at 35°C"}})
				case strings.HasPrefix(line, "500 g flour"):
					out = append(out, map[string]any{"input": line, "ingredient": map[string]any{
						"quantity": 500.0, "unit": map[string]any{"id": "u-gram", "name": "gram"},
						"food": map[string]any{"name": "Flour"}, "note": ""}})
				case strings.HasPrefix(line, "2 pinches"):
					out = append(out, map[string]any{"input": line, "ingredient": map[string]any{
						"quantity": 2.0, "unit": map[string]any{"name": "pinch"},
						"food": map[string]any{"name": "flour"}, "note": "for dusting"}})
				case strings.HasPrefix(line, "3 eggs"):
					out = append(out, map[string]any{"input": line, "ingredient": map[string]any{
						"quantity": 3.0, "unit": nil, "food": map[string]any{"id": "f-egg", "name": "egg"}, "note": ""}})
				default:
					out = append(out, map[string]any{"input": line, "ingredient": map[string]any{
						"quantity": 0.0, "unit": nil, "food": nil, "note": line}})
				}
			}
			json.NewEncoder(w).Encode(out)
		case (r.URL.Path == "/api/foods" || r.URL.Path == "/api/units") && r.Method == "POST":
			var b map[string]any
			json.NewDecoder(r.Body).Decode(&b)
			name := b["name"].(string)
			f.created = append(f.created, r.URL.Path[5:]+":"+name)
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(map[string]any{"id": "new-" + strings.ToLower(name), "name": name})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.srv.Close)
	cfg.MealieURL = f.srv.URL
	cfg.IngredientParser = "openai"
	mealie = &mealieClient{}
	return f
}

const breadRecipe = `{"recipeIngredient":[
 {"title":"Dough","note":"432 g water, at 35°C","display":"432 g water, at 35°C","quantity":0,"unit":null,"food":null,"referenceId":"r1"},
 {"note":"500 g flour","quantity":0,"unit":null,"food":null,"referenceId":"r2"},
 {"note":"2 pinches flour, for dusting","quantity":0,"unit":null,"food":null,"referenceId":"r3"},
 {"note":"3 eggs","quantity":0,"unit":null,"food":null,"referenceId":"r4"},
 {"title":"Topping","note":"Whatever you like","quantity":0,"unit":null,"food":null,"referenceId":"r5"},
 {"note":"by hand","quantity":1,"unit":null,"food":{"id":"f-salt","name":"salt"},"referenceId":"r6"}
]}`

func TestParseIngredients(t *testing.T) {
	setup(t)
	f := newParseMealie(t, breadRecipe)
	parsed, left, err := mealie.ParseIngredients("bread")
	if err != nil || parsed != 4 || left != 1 {
		t.Fatalf("parsed=%d left=%d err=%v", parsed, left, err)
	}
	if got := f.parserReq["ingredients"].([]any); len(got) != 5 || f.parserReq["parser"] != "openai" {
		t.Fatalf("the line that already has a food must not be sent: %v", f.parserReq)
	}
	if len(f.patched) != 6 {
		t.Fatalf("every ingredient must be saved back, got %d", len(f.patched))
	}

	water := f.patched[0]
	if water["quantity"].(float64) != 432 || water["note"] != "at 35°C" || water["display"] != "" ||
		water["originalText"] != "432 g water, at 35°C" || water["title"] != "Dough" || water["referenceId"] != "r1" ||
		water["unit"].(map[string]any)["id"] != "u-gram" || water["food"].(map[string]any)["id"] != "new-water" {
		t.Fatalf("water: %v", water)
	}
	// "Flour" and "flour" are one new food, created once; the new unit is created too.
	if strings.Join(f.created, ",") != "foods:water,foods:Flour,units:pinch" {
		t.Fatalf("created %v", f.created)
	}
	if f.patched[2]["food"].(map[string]any)["id"] != "new-flour" || f.patched[2]["unit"].(map[string]any)["id"] != "new-pinch" {
		t.Fatalf("dusting flour: %v", f.patched[2])
	}
	if eggs := f.patched[3]; eggs["unit"] != nil || eggs["food"].(map[string]any)["id"] != "f-egg" {
		t.Fatalf("eggs: %v", eggs)
	}
	// Not split by the parser, and already split before: both untouched.
	if top := f.patched[4]; top["note"] != "Whatever you like" || top["food"] != nil || top["title"] != "Topping" {
		t.Fatalf("topping: %v", top)
	}
	if salt := f.patched[5]; salt["note"] != "by hand" || salt["quantity"].(float64) != 1 {
		t.Fatalf("salt: %v", salt)
	}
}

func TestParseNothingToDo(t *testing.T) {
	setup(t)
	f := newParseMealie(t, `{"recipeIngredient":[{"note":"","quantity":1,"food":{"id":"f","name":"salt"}}]}`)
	if parsed, left, err := mealie.ParseIngredients("bread"); err != nil || parsed != 0 || left != 0 {
		t.Fatalf("parsed=%d left=%d err=%v", parsed, left, err)
	}
	if f.parserReq != nil || f.patched != nil {
		t.Fatal("nothing to split: the parser and the recipe must not be touched")
	}
}

func TestParseFailureLeavesRecipeAlone(t *testing.T) {
	setup(t)
	f := newParseMealie(t, breadRecipe)
	f.parseCode = 400
	_, left, err := mealie.ParseIngredients("bread")
	var he *httpError
	if !errors.As(err, &he) || left != 5 || f.patched != nil || len(f.created) != 0 {
		t.Fatalf("left=%d err=%v patched=%v created=%v", left, err, f.patched, f.created)
	}
}

func TestReplyMentionsIngredients(t *testing.T) {
	f, _ := setup(t)
	cfg.ParseIngredients = true
	calls := 0
	parseFn = func(slug string) (int, int, error) {
		calls++
		if slug != okSlug {
			t.Fatalf("slug %q", slug)
		}
		return 16, 0, nil
	}
	handle(groupMsg(reel), f)
	drain()
	if calls != 1 || strings.Contains(f.sent[0].msg, "plain text") {
		t.Fatalf("all split: no extra line; calls=%d msg=%q", calls, f.sent[0].msg)
	}

	parseFn = func(string) (int, int, error) { return 14, 2, nil }
	handle(groupMsg(site), f)
	drain()
	if !strings.Contains(f.sent[1].msg, "2 ingredients were left as plain text") || !strings.Contains(f.sent[1].msg, okSlug) {
		t.Fatalf("msg=%q", f.sent[1].msg)
	}

	parseFn = func(string) (int, int, error) { return 0, 9, errors.New("boom") }
	handle(groupMsg(site+"/2"), f)
	drain()
	if last := f.sent[2].msg; !strings.Contains(last, "left as plain text") || !strings.Contains(last, okSlug) || strings.Contains(last, "boom") {
		t.Fatalf("a parser failure must not hide the recipe link: %q", last)
	}

	// Switched off, and for a recipe Mealie could not read: the parser is not called.
	calls = 0
	parseFn = func(string) (int, int, error) { calls++; return 0, 0, nil }
	cfg.ParseIngredients = false
	handle(groupMsg(site+"/3"), f)
	cfg.ParseIngredients = true
	importFn = func(string) (*Recipe, error) {
		return &Recipe{Slug: "x", URL: food + "/g/home/r/x", Incomplete: true}, nil
	}
	handle(groupMsg(site+"/4"), f)
	drain()
	if calls != 0 {
		t.Fatalf("parser called %d times", calls)
	}
}

func TestParseAllCommand(t *testing.T) {
	f, imported := setup(t)
	calls := 0
	parseAllFn = func() (int, int, int, error) { calls++; return 3, 41, 1, nil }
	handle(groupMsg(" !Parse "), f)
	other := groupMsg("!parse")
	other.DataMessage.GroupInfo.GroupID = "OTHER="
	handle(other, f)                    // not an allowed chat
	handle(groupMsg("!parse "+site), f) // not alone: an ordinary message with a link
	drain()
	if calls != 1 || len(*imported) != 1 {
		t.Fatalf("calls=%d imported=%v", calls, *imported)
	}
	if m := f.sent[0].msg; !strings.Contains(m, "Split 41 ingredients in 3 recipes") || !strings.Contains(m, "1 recipes could not be done") {
		t.Fatalf("msg=%q", m)
	}

	parseAllFn = func() (int, int, int, error) { return 0, 0, 0, &httpError{401, ""} }
	handle(groupMsg("!parse"), f)
	drain()
	if last := f.sent[len(f.sent)-1].msg; !strings.Contains(last, "refused the bot's API token") {
		t.Fatalf("msg=%q", last)
	}
}

// ParseAll against a fake Mealie with two pages of recipes.
func TestParseAllWalksEveryPage(t *testing.T) {
	setup(t)
	var parsedSlugs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/recipes" && r.URL.Query().Get("page") == "1":
			w.Write([]byte(`{"totalPages":2,"items":[{"slug":"a"},{"slug":"b"}]}`))
		case r.URL.Path == "/api/recipes" && r.URL.Query().Get("page") == "2":
			w.Write([]byte(`{"totalPages":2,"items":[{"slug":"c"}]}`))
		case r.Method == "GET" && r.URL.Path == "/api/recipes/b":
			w.WriteHeader(500)
		case r.Method == "GET":
			w.Write([]byte(`{"recipeIngredient":[{"note":"3 eggs","quantity":0,"food":null}]}`))
		case r.URL.Path == "/api/parser/ingredients":
			w.Write([]byte(`[{"ingredient":{"quantity":3,"unit":null,"food":{"id":"f-egg","name":"egg"},"note":""}}]`))
		case r.Method == "PATCH":
			parsedSlugs = append(parsedSlugs, r.URL.Path[len("/api/recipes/"):])
			w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	cfg.MealieURL = srv.URL
	cfg.IngredientParser = "openai"
	mealie = &mealieClient{}
	recipes, lines, failed, err := mealie.ParseAll()
	if err != nil || recipes != 2 || lines != 2 || failed != 1 || strings.Join(parsedSlugs, ",") != "a,c" {
		t.Fatalf("recipes=%d lines=%d failed=%d err=%v patched=%v", recipes, lines, failed, err, parsedSlugs)
	}
}

func TestKeepRange(t *testing.T) {
	for _, c := range []struct{ line, note, want string }{
		{"½–1 tsp garlic powder", "", "(½–1)"},
		{"2 to 3 cloves garlic, crushed", "crushed", "(2 to 3) crushed"},
		{"about 350-400 g flour", "", "(350-400)"},
		{"1 1/2-2 cups stock", "warm", "(1 1/2-2) warm"},
		{"432 g water, at 35°C", "at 35°C", "at 35°C"},
		{"1 2-inch piece ginger", "2-inch piece", "2-inch piece"},
		{"1 can (14-oz) tomatoes", "14-oz", "14-oz"},
		{"3 eggs", "", ""},
		{"2 to 3 cloves garlic", "(2 to 3) crushed", "(2 to 3) crushed"},
	} {
		if got := keepRange(c.line, c.note); got != c.want {
			t.Errorf("keepRange(%q, %q) = %q, want %q", c.line, c.note, got, c.want)
		}
	}
	if got := keepRange("3 eggs", nil); got != "" {
		t.Errorf("nil note: %q", got)
	}
}
