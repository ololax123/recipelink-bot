package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const (
	reel   = "https://www.instagram.com/reel/DfFfQ-vuJzY/"
	site   = "https://example.com/recipes/pancakes"
	food   = "https://food.example.org"
	bot    = "+358999000000"
	okSlug = "pancakes"
)

type sentMsg struct {
	info *MsgInfo
	msg  string
}

type fakeTransport struct {
	mu   sync.Mutex
	sent []sentMsg
}

func (f *fakeTransport) Send(info *MsgInfo, msg string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, sentMsg{info, msg})
	return nil
}
func (f *fakeTransport) Run(context.Context) error { return nil }

// setup: one allowed group ("GRP="), a fake Mealie, an empty queue and no pause.
func setup(t *testing.T) (*fakeTransport, *[]string) {
	t.Helper()
	t.Setenv("SIGNAL_NUMBER", bot)
	t.Setenv("ALLOWED_CHATS", "GRP=")
	t.Setenv("MEALIE_URL", food)
	t.Setenv("MEALIE_TOKEN", "tok")
	t.Setenv("IMPORT_DELAY", "0")
	t.Setenv("PARSE_INGREDIENTS", "0") // tests that want it switch it on
	cfg = loadConfig()
	parseFn = func(string) (int, int, error) { return 0, 0, nil }
	parseAllFn = func() (int, int, int, error) { return 0, 0, 0, nil }
	seen.Lock()
	seen.m = map[string]time.Time{}
	seen.Unlock()
	for len(queue) > 0 {
		<-queue
	}
	var imported []string
	importFn = func(link string) (*Recipe, error) {
		imported = append(imported, link)
		return &Recipe{Slug: okSlug, Name: "Pancakes", URL: food + "/g/home/r/" + okSlug}, nil
	}
	return &fakeTransport{}, &imported
}

// drain runs everything that handle() queued, the way the worker would.
func drain() {
	for len(queue) > 0 {
		process(<-queue)
	}
}

func groupMsg(text string) *Envelope {
	return &Envelope{SourceNumber: "+358401111111", Timestamp: 1,
		DataMessage: &DataMessage{Timestamp: 1, Message: text, GroupInfo: &GroupInfo{GroupID: "GRP="}}}
}

func TestImportsLinkAndReplies(t *testing.T) {
	f, imported := setup(t)
	handle(groupMsg("try this "+reel+" !"), f)
	drain()
	if len(*imported) != 1 || (*imported)[0] != reel {
		t.Fatalf("imported %v", *imported)
	}
	if len(f.sent) != 1 || !strings.Contains(f.sent[0].msg, food+"/g/home/r/"+okSlug) ||
		!strings.Contains(f.sent[0].msg, "Pancakes") || f.sent[0].info.GroupID != "GRP=" {
		t.Fatalf("unexpected: %+v", f.sent)
	}
}

func TestSeveralLinksInOneMessage(t *testing.T) {
	f, imported := setup(t)
	handle(groupMsg(reel+"\n"+site+" and again "+reel), f)
	drain()
	if len(*imported) != 2 || len(f.sent) != 2 {
		t.Fatalf("imported %v, sent %d", *imported, len(f.sent))
	}
}

func TestOnlyAllowedChats(t *testing.T) {
	f, imported := setup(t)
	other := groupMsg(reel)
	other.DataMessage.GroupInfo.GroupID = "OTHER="
	handle(other, f)
	direct := &Envelope{SourceNumber: "+358401111111", DataMessage: &DataMessage{Timestamp: 1, Message: reel}}
	handle(direct, f)
	drain()
	if len(*imported) != 0 {
		t.Fatalf("imported from a chat that is not allowed: %v", *imported)
	}

	cfg.AllowedChats = map[string]bool{} // an empty list allows nothing
	handle(groupMsg(reel), f)
	drain()
	if len(*imported) != 0 {
		t.Fatal("an empty ALLOWED_CHATS must not mean every chat")
	}

	cfg.AllowedChats = map[string]bool{"group.R1JQPQ==": true, "+358401111111": true}
	handle(groupMsg(reel), f)
	handle(&Envelope{SourceNumber: "+358401111111", DataMessage: &DataMessage{Timestamp: 1, Message: site}}, f)
	drain()
	if len(*imported) != 2 {
		t.Fatalf("REST-style group id and a 1:1 number should be allowed: %v", *imported)
	}
}

func TestNoLoopAndNoDuplicates(t *testing.T) {
	f, imported := setup(t)
	handle(groupMsg(reel), f)
	drain()
	handle(groupMsg(f.sent[0].msg), f)                    // the bot's own reply
	handle(groupMsg("made it! "+food+"/g/home/r/x"), f)   // a link to Mealie itself
	handle(groupMsg(reel+"?igsh=abc123&utm_source=x"), f) // same post, shared again
	handle(groupMsg("https://WWW.instagram.com/reel/DfFfQ-vuJzY"), f)
	drain()
	if len(*imported) != 1 || len(f.sent) != 1 {
		t.Fatalf("imported %v, sent %d", *imported, len(f.sent))
	}
}

func TestOwnMessages(t *testing.T) {
	f, imported := setup(t)
	own := &Envelope{SourceNumber: bot, Timestamp: 2}
	own.SyncMessage = &struct {
		SentMessage *SentMessage `json:"sentMessage"`
	}{&SentMessage{DataMessage: DataMessage{Timestamp: 2, Message: reel, GroupInfo: &GroupInfo{GroupID: "GRP="}}}}
	cfg.ImportOwn = false
	handle(own, f)
	drain()
	if len(*imported) != 0 {
		t.Fatal("IMPORT_OWN=0 must ignore own messages")
	}
	cfg.ImportOwn = true
	handle(own, f)
	drain()
	if len(*imported) != 1 {
		t.Fatal("own message should be imported")
	}
}

func TestFailureIsReportedAndCanBeRetried(t *testing.T) {
	f, _ := setup(t)
	calls := 0
	importFn = func(string) (*Recipe, error) {
		calls++
		return nil, &httpError{400, "No recipe was found in the provided source"}
	}
	handle(groupMsg(site), f)
	drain()
	if len(f.sent) != 1 || !strings.Contains(f.sent[0].msg, "Could not import "+site) ||
		!strings.Contains(f.sent[0].msg, "No recipe was found") {
		t.Fatalf("unexpected: %+v", f.sent)
	}
	handle(groupMsg(site), f) // posting it again tries again
	drain()
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}

	importFn = func(string) (*Recipe, error) { return nil, errors.New("dial tcp: refused") }
	handle(groupMsg(reel), f)
	drain()
	if last := f.sent[len(f.sent)-1].msg; !strings.Contains(last, "could not be reached") || strings.Contains(last, "dial tcp") {
		t.Fatalf("network errors should be reported without internals: %q", last)
	}
}

func TestIncompleteRecipeIsFlagged(t *testing.T) {
	f, _ := setup(t)
	importFn = func(string) (*Recipe, error) {
		return &Recipe{Slug: "x", Name: strings.Repeat("caption ", 60), URL: food + "/g/home/r/x", Incomplete: true}, nil
	}
	handle(groupMsg(reel), f)
	drain()
	if len(f.sent) != 1 || !strings.Contains(f.sent[0].msg, "found no recipe text") ||
		!strings.Contains(f.sent[0].msg, food+"/g/home/r/x") || strings.Contains(f.sent[0].msg, "caption") {
		t.Fatalf("unexpected: %+v", f.sent)
	}
}

func TestLinkParsing(t *testing.T) {
	setup(t)
	got := findLinks("a (" + site + "), b <" + reel + "> c http://x.test/a?b=1&c=2. no link: ftp://x www.y.z")
	want := []string{site, reel, "http://x.test/a?b=1&c=2"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("got %v", got)
	}
	if n := shorten(strings.Repeat("ä", 200)); len([]rune(n)) != maxName {
		t.Fatalf("shorten: %d runes", len([]rune(n)))
	}
}

func TestWorkerPausesBetweenImports(t *testing.T) {
	f, imported := setup(t)
	cfg.ImportDelay = 150 * time.Millisecond
	var mu sync.Mutex
	var times []time.Time
	importFn = func(link string) (*Recipe, error) {
		mu.Lock()
		times = append(times, time.Now())
		mu.Unlock()
		return &Recipe{Slug: "s", Name: "n", URL: food + "/g/home/r/s"}, nil
	}
	_ = imported
	handle(groupMsg(reel+" "+site), f)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go worker(ctx)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(times)
		mu.Unlock()
		if n == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(times) != 2 || times[1].Sub(times[0]) < 140*time.Millisecond {
		t.Fatalf("imports were not spaced out: %v", times)
	}
}

// ---------------------------------------------------------------- Mealie client against a fake Mealie

func fakeMealie(t *testing.T, instructions string, status int) (*httptest.Server, *[]string) {
	t.Helper()
	var log []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/users/self":
			w.Write([]byte(`{"groupSlug":"home"}`))
		case r.URL.Path == "/api/recipes/create/url" && r.Method == "POST":
			var b map[string]any
			json.NewDecoder(r.Body).Decode(&b)
			log = append(log, b["url"].(string))
			if status != 201 {
				w.WriteHeader(status)
				w.Write([]byte(`{"detail":{"message":"No recipe was found in the provided source","error":true}}`))
				return
			}
			w.WriteHeader(201)
			w.Write([]byte(`"smashed-potatoes"`))
		case r.URL.Path == "/api/recipes/smashed-potatoes":
			w.Write([]byte(`{"name":"Smashed potatoes","recipeInstructions":[{"text":"` + instructions + `"}]}`))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	cfg.MealieURL = srv.URL
	mealie = &mealieClient{}
	return srv, &log
}

func TestMealieImport(t *testing.T) {
	setup(t)
	srv, calls := fakeMealie(t, "Boil the potatoes.", 201)
	rec, err := mealie.Import(reel)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Name != "Smashed potatoes" || rec.URL != srv.URL+"/g/home/r/smashed-potatoes" || rec.Incomplete {
		t.Fatalf("unexpected %+v", rec)
	}
	if len(*calls) != 1 || (*calls)[0] != reel {
		t.Fatalf("calls %v", *calls)
	}
}

func TestMealieImportWithoutInstructions(t *testing.T) {
	setup(t)
	fakeMealie(t, "Could not detect instructions", 201)
	rec, err := mealie.Import(reel)
	if err != nil || !rec.Incomplete {
		t.Fatalf("want an incomplete recipe, got %+v %v", rec, err)
	}
}

func TestMealieErrors(t *testing.T) {
	setup(t)
	fakeMealie(t, "", 400)
	_, err := mealie.Import(site)
	var he *httpError
	if !errors.As(err, &he) || he.Code != 400 || he.Detail != "No recipe was found in the provided source" {
		t.Fatalf("unexpected error %v", err)
	}

	cfg.MealieToken = "wrong"
	mealie = &mealieClient{}
	if _, err := mealie.Import(site); err == nil || !strings.Contains(reason(err), "refused the bot's API token") {
		t.Fatalf("bad token: %v", err)
	}
}

func TestTokenFromFile(t *testing.T) {
	p := t.TempDir() + "/token"
	if err := writeFile(p, "  filetok\n"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MEALIE_TOKEN", "envtok")
	t.Setenv("MEALIE_TOKEN_FILE", p)
	if got := loadConfig().MealieToken; got != "filetok" {
		t.Fatalf("token %q", got)
	}
}

// ---------------------------------------------------------------- transports

func TestRestSendPayload(t *testing.T) {
	setup(t)
	var gotURL string
	var body map[string]any
	r := &RestTransport{post: func(u string, b []byte) error {
		gotURL = u
		return json.Unmarshal(b, &body)
	}}
	r.Send(&MsgInfo{GroupID: "GRP=", Peer: "+358401", QuoteTS: 5, QuoteAuthor: "+358401"}, "hi")
	if !strings.HasSuffix(gotURL, "/v2/send") || body["recipients"].([]any)[0] != "group.R1JQPQ==" ||
		body["quote_timestamp"].(float64) != 5 || body["number"] != bot {
		t.Fatalf("bad payload %s %v", gotURL, body)
	}
}

// End-to-end: fake signal-cli-rest-api (websocket receive + /v2/send) and fake Mealie.
func TestRestWebsocketE2E(t *testing.T) {
	setup(t)
	mealieSrv, _ := fakeMealie(t, "Boil the potatoes.", 201)
	importFn = func(link string) (*Recipe, error) { return mealie.Import(link) }
	sent := make(chan map[string]any, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/receive/"):
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			frame, _ := json.Marshal(map[string]any{"account": bot, "envelope": groupMsg(reel)})
			c.Write(r.Context(), websocket.MessageText, frame)
			<-r.Context().Done()
		case r.URL.Path == "/v2/send":
			var b map[string]any
			json.NewDecoder(r.Body).Decode(&b)
			sent <- b
			w.WriteHeader(201)
		}
	}))
	defer srv.Close()
	cfg.SignalURL = srv.URL

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go worker(ctx)
	go (&RestTransport{}).Run(ctx)
	select {
	case b := <-sent:
		if !strings.Contains(b["message"].(string), mealieSrv.URL+"/g/home/r/smashed-potatoes") ||
			b["recipients"].([]any)[0] != "group.R1JQPQ==" {
			t.Fatalf("bad message %v", b)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for send")
	}
}

// End-to-end: fake signal-cli `daemon --tcp`.
func TestJSONRPCE2E(t *testing.T) {
	setup(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	cfg.SignalHost = host
	cfg.SignalPort, _ = strconv.Atoi(port)

	got := make(chan map[string]any, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		note, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "receive",
			"params": map[string]any{"envelope": groupMsg(site)}})
		c.Write(append(note, '\n'))
		sc := bufio.NewScanner(c)
		if sc.Scan() {
			var m map[string]any
			json.Unmarshal(sc.Bytes(), &m)
			got <- m
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go worker(ctx)
	go (&JSONRPCTransport{}).Run(ctx)
	select {
	case m := <-got:
		p := m["params"].(map[string]any)
		if m["method"] != "send" || p["groupId"] != "GRP=" || !strings.Contains(p["message"].(string), okSlug) {
			t.Fatalf("bad request %v", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for send")
	}
}

// ---------------------------------------------------------------- AI fallback

// aiMealie is a fake Mealie with a normal importer, an AI importer and recipe
// delete. urlStatus/aiStatus choose how each importer answers; instructions is
// what the recipe the normal importer saved contains.
type aiMealie struct {
	urlStatus, aiStatus int
	urlInstructions     string
	framesFine          bool     // the AI import with pictures works even if aiStatus says otherwise
	aiIngredients       int      // how many ingredient lines the AI recipe has
	aiInstructions      string   // what the AI recipe contains; "" means real instructions
	calls               []string // "url", "ai:<url field>", "delete:<slug>"
}

func (a *aiMealie) serve(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fail := func(code int) {
			w.WriteHeader(code)
			w.Write([]byte(`{"detail":{"message":"No recipe was found in the provided source"}}`))
		}
		switch {
		case r.URL.Path == "/api/users/self":
			w.Write([]byte(`{"groupSlug":"home"}`))
		case r.URL.Path == "/api/recipes/create/url" && r.Method == "POST":
			a.calls = append(a.calls, "url")
			if a.urlStatus != 201 {
				fail(a.urlStatus)
				return
			}
			w.WriteHeader(201)
			w.Write([]byte(`"empty-page"`))
		case r.URL.Path == "/api/recipes/create/ai" && r.Method == "POST":
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				w.WriteHeader(400)
				return
			}
			imgs := len(r.MultipartForm.File["images"])
			if imgs > 0 {
				a.calls = append(a.calls, "ai+"+strconv.Itoa(imgs)+"images:"+r.FormValue("url"))
			} else {
				a.calls = append(a.calls, "ai:"+r.FormValue("url"))
			}
			if a.aiStatus != 201 && !(imgs > 0 && a.framesFine) {
				fail(a.aiStatus)
				return
			}
			w.WriteHeader(201)
			if imgs > 0 {
				w.Write([]byte(`"from-frames"`))
			} else {
				w.Write([]byte(`"smashed-potatoes"`))
			}
		case r.URL.Path == "/api/recipes/from-frames" && r.Method == "GET":
			w.Write([]byte(`{"name":"From the frames","recipeIngredient":[{"note":"a"},{"note":"b"},{"note":"c"}],"recipeInstructions":[{"text":"Stir."}]}`))
		case r.URL.Path == "/api/recipes/empty-page" && r.Method == "GET":
			w.Write([]byte(`{"name":"A caption","recipeInstructions":[{"text":"` + a.urlInstructions + `"}]}`))
		case r.URL.Path == "/api/recipes/smashed-potatoes" && r.Method == "GET":
			ins := a.aiInstructions
			if ins == "" {
				ins = "Boil the potatoes."
			}
			ing := strings.TrimSuffix(strings.Repeat(`{"note":"x"},`, a.aiIngredients), ",")
			w.Write([]byte(`{"name":"Smashed potatoes","recipeIngredient":[` + ing + `],"recipeInstructions":[{"text":"` + ins + `"}]}`))
		case r.Method == "DELETE" && strings.HasPrefix(r.URL.Path, "/api/recipes/"):
			a.calls = append(a.calls, "delete:"+strings.TrimPrefix(r.URL.Path, "/api/recipes/"))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	cfg.MealieURL = srv.URL
	mealie = &mealieClient{}
}

func TestAIFallbackWhenImportFails(t *testing.T) {
	setup(t)
	a := &aiMealie{urlStatus: 400, aiStatus: 201}
	a.serve(t)
	rec, err := mealie.Import(reel)
	if err != nil || !rec.AI || rec.Incomplete || rec.Name != "Smashed potatoes" {
		t.Fatalf("want an AI recipe, got %+v %v", rec, err)
	}
	if got := strings.Join(a.calls, ","); got != "url,ai:"+reel {
		t.Fatalf("calls: %s", got)
	}
}

func TestAIFallbackWhenNothingWasFound(t *testing.T) {
	setup(t)
	a := &aiMealie{urlStatus: 201, urlInstructions: noInstructions, aiStatus: 201}
	a.serve(t)
	rec, err := mealie.Import(reel)
	if err != nil || !rec.AI || rec.Slug != "smashed-potatoes" {
		t.Fatalf("want the AI recipe, got %+v %v", rec, err)
	}
	// the empty page the normal importer saved is removed, so there is one recipe
	if got := strings.Join(a.calls, ","); got != "url,ai:"+reel+",delete:empty-page" {
		t.Fatalf("calls: %s", got)
	}
}

func TestAIFailsTooReportsTheFirstProblem(t *testing.T) {
	setup(t)
	a := &aiMealie{urlStatus: 400, aiStatus: 500}
	a.serve(t)
	_, err := mealie.Import(site)
	var he *httpError
	if !errors.As(err, &he) || he.Code != 400 || !strings.Contains(he.Detail, "No recipe was found") {
		t.Fatalf("want the normal importer's error, got %v", err)
	}
}

func TestAIFindsNothingEitherKeepsFirstResult(t *testing.T) {
	setup(t)
	a := &aiMealie{urlStatus: 201, urlInstructions: noInstructions, aiInstructions: noInstructions, aiStatus: 201}
	a.serve(t)
	rec, err := mealie.Import(reel)
	if err != nil || rec.AI || !rec.Incomplete || rec.Slug != "empty-page" {
		t.Fatalf("want the first (incomplete) recipe back, got %+v %v", rec, err)
	}
	// the useless AI recipe is removed, the first one is left for a human
	if got := strings.Join(a.calls, ","); got != "url,ai:"+reel+",delete:smashed-potatoes" {
		t.Fatalf("calls: %s", got)
	}
}

func TestAIRecipeWithIngredientsButNoStepsIsKept(t *testing.T) {
	setup(t)
	a := &aiMealie{urlStatus: 201, urlInstructions: noInstructions, aiInstructions: noInstructions, aiStatus: 201, aiIngredients: 4}
	a.serve(t)
	rec, err := mealie.Import(reel)
	if err != nil || !rec.AI || rec.Slug != "smashed-potatoes" || !rec.Incomplete || rec.Ingredients != 4 {
		t.Fatalf("want the AI recipe (ingredients, no steps), got %+v %v", rec, err)
	}
	if got := strings.Join(a.calls, ","); got != "url,ai:"+reel+",delete:empty-page" {
		t.Fatalf("calls: %s", got)
	}

	f, _ := setup(t)
	importFn = func(string) (*Recipe, error) { return rec, nil }
	handle(groupMsg(reel), f)
	drain()
	if len(f.sent) != 1 || !strings.Contains(f.sent[0].msg, "no steps were found") {
		t.Fatalf("unexpected: %+v", f.sent)
	}
}

func TestNoAIWhenSwitchedOffOrWhenTokenRefused(t *testing.T) {
	setup(t)
	a := &aiMealie{urlStatus: 400, aiStatus: 201}
	a.serve(t)
	cfg.AIFallback = false
	if _, err := mealie.Import(site); err == nil {
		t.Fatal("with AI_FALLBACK=0 the failure must be reported")
	}
	if strings.Contains(strings.Join(a.calls, ","), "ai:") {
		t.Fatalf("AI was used although it is switched off: %v", a.calls)
	}

	cfg.AIFallback = true
	cfg.MealieToken = "wrong"
	mealie = &mealieClient{}
	a.calls = nil
	if _, err := mealie.Import(site); err == nil {
		t.Fatal("a refused token must be reported")
	}
	if len(a.calls) != 0 {
		t.Fatalf("a refused token should not trigger the AI importer: %v", a.calls)
	}
}

func TestAIResultIsMarkedInTheReply(t *testing.T) {
	f, _ := setup(t)
	importFn = func(string) (*Recipe, error) {
		return &Recipe{Slug: "x", Name: "Pancakes", URL: food + "/g/home/r/x", AI: true}, nil
	}
	handle(groupMsg(reel), f)
	drain()
	if len(f.sent) != 1 || !strings.Contains(f.sent[0].msg, "read with AI") {
		t.Fatalf("unexpected: %+v", f.sent)
	}
}

// ---------------------------------------------------------------- frames from the video

// videoTools pretends yt-dlp and ffmpeg exist and returns two frames for any link;
// grabbed lists the links frames were asked for.
func videoTools(t *testing.T) *[]string {
	t.Helper()
	var grabbed []string
	oldHave, oldGrab := haveVideoTools, grabFrames
	t.Cleanup(func() { haveVideoTools, grabFrames = oldHave, oldGrab })
	haveVideoTools = func() bool { return true }
	grabFrames = func(link string) ([]frame, error) {
		grabbed = append(grabbed, link)
		return []frame{{"frame01.jpg", []byte("a")}, {"frame02.jpg", []byte("b")}}, nil
	}
	return &grabbed
}

func TestFramesAreTheThirdStep(t *testing.T) {
	setup(t)
	grabbed := videoTools(t)
	// normal import: nothing; AI import: ingredients but no steps; frames: a full recipe
	a := &aiMealie{urlStatus: 201, urlInstructions: noInstructions, aiStatus: 201, aiInstructions: noInstructions, aiIngredients: 2}
	a.serve(t)
	rec, err := mealie.Import(reel)
	if err != nil || !rec.Frames || !rec.AI || rec.Slug != "from-frames" || rec.Incomplete {
		t.Fatalf("want the recipe made from frames, got %+v %v", rec, err)
	}
	want := "url,ai:" + reel + ",ai+2images:" + reel + ",delete:empty-page,delete:smashed-potatoes"
	if got := strings.Join(a.calls, ","); got != want {
		t.Fatalf("calls:\n got %s\nwant %s", got, want)
	}
	if len(*grabbed) != 1 || (*grabbed)[0] != reel {
		t.Fatalf("grabbed %v", *grabbed)
	}
}

func TestNoFramesWhenTheAIFoundSteps(t *testing.T) {
	setup(t)
	grabbed := videoTools(t)
	a := &aiMealie{urlStatus: 400, aiStatus: 201} // the AI recipe has steps
	a.serve(t)
	rec, err := mealie.Import(reel)
	if err != nil || rec.Frames || rec.Slug != "smashed-potatoes" || len(*grabbed) != 0 {
		t.Fatalf("frames must only be tried when the AI import found no steps: %+v %v %v", rec, err, *grabbed)
	}
}

func TestFramesAlsoWhenTheAIImportFails(t *testing.T) {
	setup(t)
	videoTools(t)
	// the normal import fails, the plain AI import errors, the one with pictures works
	a := &aiMealie{urlStatus: 400, aiStatus: 400, framesFine: true}
	a.serve(t)
	rec, err := mealie.Import(reel)
	if err != nil || !rec.Frames || rec.Slug != "from-frames" {
		t.Fatalf("want the recipe made from frames, got %+v %v", rec, err)
	}
	if got := strings.Join(a.calls, ","); got != "url,ai:"+reel+",ai+2images:"+reel {
		t.Fatalf("calls: %s", got)
	}
}

func TestFrameProblemsKeepTheAIResult(t *testing.T) {
	setup(t)
	videoTools(t)
	grabFrames = func(string) ([]frame, error) { return nil, errors.New("yt-dlp: not a video") }
	a := &aiMealie{urlStatus: 201, urlInstructions: noInstructions, aiStatus: 201, aiInstructions: noInstructions, aiIngredients: 2}
	a.serve(t)
	rec, err := mealie.Import(site)
	if err != nil || !rec.AI || rec.Frames || rec.Slug != "smashed-potatoes" || rec.Ingredients != 2 {
		t.Fatalf("want the AI recipe with ingredients, got %+v %v", rec, err)
	}
	if got := strings.Join(a.calls, ","); got != "url,ai:"+site+",delete:empty-page" {
		t.Fatalf("calls: %s", got)
	}
}

func TestFramesCanBeSwitchedOffOrMissing(t *testing.T) {
	setup(t)
	grabbed := videoTools(t)
	a := &aiMealie{urlStatus: 201, urlInstructions: noInstructions, aiStatus: 201, aiInstructions: noInstructions}
	a.serve(t)
	cfg.FrameFallback = false
	mealie.Import(reel)
	cfg.FrameFallback = true
	haveVideoTools = func() bool { return false } // yt-dlp / ffmpeg not installed
	mealie.Import(reel)
	if len(*grabbed) != 0 {
		t.Fatalf("frames were taken although switched off or unavailable: %v", *grabbed)
	}
}

func TestPickBest(t *testing.T) {
	steps := &Recipe{Slug: "steps", Ingredients: 1}
	many := &Recipe{Slug: "many", Incomplete: true, Ingredients: 9}
	none := &Recipe{Slug: "none", Incomplete: true}
	if pickBest([]*Recipe{none, many, steps}) != steps {
		t.Fatal("a recipe with steps beats one with many ingredients")
	}
	if pickBest([]*Recipe{none, many}) != many {
		t.Fatal("more ingredients wins")
	}
	if pickBest([]*Recipe{none, {Slug: "later", Incomplete: true}}) != none {
		t.Fatal("on a tie the earlier attempt wins")
	}
	if pickBest(nil) != nil {
		t.Fatal("nothing in, nothing out")
	}
}

func TestExtractFramesWithRealFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	dir := t.TempDir()
	video := dir + "/v.mp4"
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=duration=20:size=1280x720:rate=10",
		"-pix_fmt", "yuv420p", video).CombinedOutput(); err != nil {
		t.Skipf("cannot make a test video: %v %s", err, out)
	}
	frames, err := extractFrames(context.Background(), video, dir, 5)
	if err != nil || len(frames) != 5 {
		t.Fatalf("got %d frames, %v", len(frames), err)
	}
	for _, f := range frames {
		if len(f.Data) < 1000 || f.Data[0] != 0xFF || f.Data[1] != 0xD8 {
			t.Fatalf("%s is not a JPEG", f.Name)
		}
	}
}

// ---------------------------------------------------------------- cost: skip what Mealie already has

func TestExistingRecipeIsNotImportedAgain(t *testing.T) {
	setup(t)
	instructions := "Boil."
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/users/self":
			w.Write([]byte(`{"groupSlug":"home"}`))
		case r.URL.Path == "/api/recipes" && r.Method == "GET":
			calls = append(calls, "lookup:"+r.URL.Query().Get("queryFilter"))
			w.Write([]byte(`{"items":[{"slug":"other","orgURL":"https://www.instagram.com/reel/DfFfQ-vuJzYXX/"},{"slug":"old","orgURL":"` + reel + `?igsh=zzz"}]}`))
		case r.URL.Path == "/api/recipes/old":
			w.Write([]byte(`{"name":"Old one","recipeInstructions":[{"text":"` + instructions + `"}]}`))
		case r.URL.Path == "/api/recipes/create/url":
			calls = append(calls, "url")
			w.WriteHeader(201)
			w.Write([]byte(`"old"`))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	cfg.MealieURL = srv.URL
	cfg.AIFallback = false
	mealie = &mealieClient{}

	rec, err := mealie.Import(reel + "?igsh=abc&img_index=3")
	if err != nil || !rec.Existing || rec.Slug != "old" {
		t.Fatalf("want the existing recipe, got %+v %v", rec, err)
	}
	want := `lookup:orgURL LIKE "https://www.instagram.com/reel/DfFfQ-vuJzY%"`
	if len(calls) != 1 || calls[0] != want {
		t.Fatalf("calls %v", calls)
	}

	// an incomplete old import does not count: the link is imported again
	instructions = noInstructions
	calls = nil
	if rec, _ := mealie.Import(reel); rec == nil || rec.Existing || len(calls) != 2 || calls[1] != "url" {
		t.Fatalf("an incomplete recipe must be retried: %+v %v", rec, calls)
	}

	cfg.SkipExisting = false
	instructions = "Boil."
	calls = nil
	if rec, _ := mealie.Import(reel); rec == nil || rec.Existing || len(calls) != 1 || calls[0] != "url" {
		t.Fatalf("SKIP_EXISTING=0 must import without a lookup: %+v %v", rec, calls)
	}

	f, _ := setup(t)
	importFn = func(string) (*Recipe, error) {
		return &Recipe{Slug: "old", Name: "Old one", URL: food + "/g/home/r/old", Existing: true}, nil
	}
	handle(groupMsg(reel), f)
	drain()
	if len(f.sent) != 1 || !strings.Contains(f.sent[0].msg, "already in Mealie") {
		t.Fatalf("unexpected: %+v", f.sent)
	}
}

func TestNoFramesWhenTheAIItselfIsBroken(t *testing.T) {
	setup(t)
	grabbed := videoTools(t)
	a := &aiMealie{urlStatus: 400, aiStatus: 500} // AI provider down: pictures would fail too
	a.serve(t)
	if _, err := mealie.Import(reel); err == nil || len(*grabbed) != 0 {
		t.Fatalf("no video should be downloaded when the AI import is broken: %v %v", err, *grabbed)
	}
}
