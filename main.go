// recipelink-bot — sends recipe links posted in a Signal chat to Mealie.
//
// Listens to a signal-cli instance. When someone posts a link in an allowed
// chat, the bot asks Mealie to import it and replies in the same chat (quoting
// the message) with the link to the new recipe, or with what went wrong.
//
// Backends (SIGNAL_BACKEND):
//
//	rest     bbernhard/signal-cli-rest-api (default)
//	         MODE=json-rpc        -> websocket receive (REST_RECEIVE=ws, default)
//	         MODE=normal/native   -> polling           (REST_RECEIVE=poll)
//	jsonrpc  plain signal-cli `daemon --tcp HOST:PORT`
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type Config struct {
	Backend       string
	SignalURL     string
	SignalNumber  string
	RestReceive   string
	SignalHost    string
	SignalPort    int
	AllowedChats  map[string]bool
	ImportOwn     bool
	ReplyAsQuote  bool
	DedupeTTL     time.Duration
	ImportDelay   time.Duration
	MealieURL     string
	MealieToken   string
	IncludeTags   bool
	AIFallback    bool
	SkipExisting  bool
	FrameFallback bool
	Frames        int
	// Split each imported ingredient line into amount, unit, food and note (parse.go)
	ParseIngredients bool
	IngredientParser string // Mealie's parser: openai, nlp or brute
	Debug            bool
}

var cfg Config

func getenv(k, def string) string {
	if v, ok := os.LookupEnv(k); ok && v != "" {
		return v
	}
	return def
}

func seconds(k, def string) time.Duration {
	n, err := strconv.Atoi(getenv(k, def))
	if err != nil || n < 0 {
		n, _ = strconv.Atoi(def)
	}
	return time.Duration(n) * time.Second
}

// mealieToken reads MEALIE_TOKEN, or the file named by MEALIE_TOKEN_FILE.
func mealieToken() string {
	if f := getenv("MEALIE_TOKEN_FILE", ""); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			log.Fatalf("MEALIE_TOKEN_FILE: %v", err)
		}
		return strings.TrimSpace(string(b))
	}
	return strings.TrimSpace(getenv("MEALIE_TOKEN", ""))
}

func loadConfig() Config {
	port, _ := strconv.Atoi(getenv("SIGNAL_PORT", "7583"))
	allowed := map[string]bool{}
	for _, c := range strings.Split(getenv("ALLOWED_CHATS", ""), ",") {
		if c = strings.TrimSpace(c); c != "" {
			allowed[c] = true
		}
	}
	return Config{
		Backend:          strings.ToLower(getenv("SIGNAL_BACKEND", "rest")),
		SignalURL:        strings.TrimRight(getenv("SIGNAL_URL", "http://signal-cli-rest-api:8080"), "/"),
		SignalNumber:     getenv("SIGNAL_NUMBER", ""),
		RestReceive:      strings.ToLower(getenv("REST_RECEIVE", "ws")),
		SignalHost:       getenv("SIGNAL_HOST", "signal-cli"),
		SignalPort:       port,
		AllowedChats:     allowed,
		ImportOwn:        getenv("IMPORT_OWN", "1") == "1",
		ReplyAsQuote:     getenv("REPLY_AS_QUOTE", "1") == "1",
		DedupeTTL:        seconds("DEDUPE_TTL", "86400"),
		ImportDelay:      seconds("IMPORT_DELAY", "20"),
		MealieURL:        strings.TrimRight(getenv("MEALIE_URL", ""), "/"),
		MealieToken:      mealieToken(),
		IncludeTags:      getenv("INCLUDE_TAGS", "0") == "1",
		AIFallback:       getenv("AI_FALLBACK", "1") == "1",
		SkipExisting:     getenv("SKIP_EXISTING", "1") == "1",
		FrameFallback:    getenv("FRAME_FALLBACK", "1") == "1",
		Frames:           frameCount(),
		ParseIngredients: getenv("PARSE_INGREDIENTS", "1") == "1",
		IngredientParser: strings.ToLower(getenv("INGREDIENT_PARSER", "openai")),
		Debug:            strings.EqualFold(getenv("LOG_LEVEL", "INFO"), "DEBUG"),
	}
}

// frameCount is FRAMES: how many pictures are taken from a video (1-30, default 10).
func frameCount() int {
	n, err := strconv.Atoi(getenv("FRAMES", "10"))
	if err != nil || n < 1 || n > 30 {
		return 10
	}
	return n
}

func debugf(format string, a ...any) {
	if cfg.Debug {
		log.Printf("DEBUG "+format, a...)
	}
}

type Transport interface {
	Send(info *MsgInfo, message string) error
	Run(ctx context.Context) error
}

func main() {
	log.SetFlags(log.LstdFlags)
	cfg = loadConfig()
	if cfg.MealieURL == "" || cfg.MealieToken == "" {
		log.Fatal("MEALIE_URL and MEALIE_TOKEN (or MEALIE_TOKEN_FILE) are required")
	}
	// Every link in an allowed chat becomes a recipe, so there is no "all chats" default.
	if len(cfg.AllowedChats) == 0 {
		log.Fatal("ALLOWED_CHATS is required: the group IDs and/or numbers whose links are imported")
	}
	log.Printf("recipelink-bot: backend=%s mealie=%s chats=%d delay=%s",
		cfg.Backend, cfg.MealieURL, len(cfg.AllowedChats), cfg.ImportDelay)

	var t Transport
	switch cfg.Backend {
	case "rest":
		if cfg.SignalNumber == "" {
			log.Fatal("SIGNAL_NUMBER is required for the rest backend")
		}
		t = &RestTransport{}
	case "jsonrpc":
		t = &JSONRPCTransport{}
	default:
		log.Fatalf("unknown SIGNAL_BACKEND %q (use rest or jsonrpc)", cfg.Backend)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := mealie.checkLogin(); err != nil {
		// Not fatal: Mealie may simply be restarting. Imports report their own errors.
		log.Printf("WARNING could not log in to Mealie yet: %v", err)
	}
	go worker(ctx)
	if err := t.Run(ctx); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
	log.Print("shutting down")
}
