package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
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
	cfg = loadConfig()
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
