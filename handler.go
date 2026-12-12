package main

import (
	"context"
	"encoding/base64"
	"errors"
	"log"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	Marker   = "⁣" // invisible separator; starts every bot reply
	PrefixOK = "🍽 "
	PrefixNo = "⚠️ "
	trailing = ".,;:!?)]}>'\""
	maxName  = 80
)

var linkRe = regexp.MustCompile(`(?i)https?://[^\s<>"']+`)

// ---------------------------------------------------------------- envelope types (same for both backends)

type GroupInfo struct {
	GroupID string `json:"groupId"`
}

type DataMessage struct {
	Timestamp int64      `json:"timestamp"`
	Message   string     `json:"message"`
	GroupInfo *GroupInfo `json:"groupInfo"`
}

type SentMessage struct {
	DataMessage
	Destination       string `json:"destination"`
	DestinationNumber string `json:"destinationNumber"`
	DestinationUUID   string `json:"destinationUuid"`
}

type Envelope struct {
	Source       string       `json:"source"`
	SourceNumber string       `json:"sourceNumber"`
	SourceUUID   string       `json:"sourceUuid"`
	Timestamp    int64        `json:"timestamp"`
	DataMessage  *DataMessage `json:"dataMessage"`
	SyncMessage  *struct {
		SentMessage *SentMessage `json:"sentMessage"`
	} `json:"syncMessage"`
}

type MsgInfo struct {
	Text        string
	GroupID     string // internal signal-cli group id ("" for 1:1)
	Peer        string
	QuoteTS     int64
	QuoteAuthor string
	Own         bool
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

func extract(e *Envelope) *MsgInfo {
	src := firstNonEmpty(e.SourceNumber, e.SourceUUID, e.Source)
	if dm := e.DataMessage; dm != nil {
		info := &MsgInfo{Text: dm.Message, Peer: src, QuoteAuthor: src,
			QuoteTS: firstTS(dm.Timestamp, e.Timestamp)}
		if dm.GroupInfo != nil {
			info.GroupID = dm.GroupInfo.GroupID
		}
		return info
	}
	if e.SyncMessage != nil && e.SyncMessage.SentMessage != nil {
		sm := e.SyncMessage.SentMessage
		info := &MsgInfo{Text: sm.Message, QuoteAuthor: src, Own: true,
			Peer:    firstNonEmpty(sm.DestinationNumber, sm.DestinationUUID, sm.Destination),
			QuoteTS: firstTS(sm.Timestamp, e.Timestamp)}
		if sm.GroupInfo != nil {
			info.GroupID = sm.GroupInfo.GroupID
		}
		if info.GroupID == "" && info.Peer == "" {
			return nil
		}
		return info
	}
	return nil
}

func firstTS(a, b int64) int64 {
	if a != 0 {
		return a
	}
	return b
}

// restGroupID: signal-cli-rest-api addresses groups as "group." + base64(internal id).
func restGroupID(internal string) string {
	return "group." + base64.StdEncoding.EncodeToString([]byte(internal))
}

// chatAllowed: only chats named in ALLOWED_CHATS. An empty list allows nothing.
func chatAllowed(info *MsgInfo) bool {
	if info.GroupID == "" {
		return cfg.AllowedChats[info.Peer]
	}
	return cfg.AllowedChats[info.GroupID] || cfg.AllowedChats[restGroupID(info.GroupID)]
}

// findLinks returns the http(s) links in a message, in order, without duplicates
// and without links to Mealie itself.
func findLinks(text string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range linkRe.FindAllString(text, -1) {
		m = strings.TrimRight(m, trailing)
		if seen[m] || isMealieLink(m) {
			continue
		}
		seen[m] = true
		out = append(out, m)
	}
	return out
}

func isMealieLink(link string) bool {
	u, err := url.Parse(link)
	if err != nil || cfg.MealieURL == "" {
		return false
	}
	m, err := url.Parse(cfg.MealieURL)
	return err == nil && strings.EqualFold(u.Host, m.Host)
}

// ---------------------------------------------------------------- duplicates

// seen remembers links that are queued or were imported, so the same link posted
// twice makes one recipe. In memory only: a restart forgets it.
var seen = struct {
	sync.Mutex
	m map[string]time.Time
}{m: map[string]time.Time{}}

// normURL drops what differs between two shares of the same post: share-tracking
// parameters, the fragment and a trailing slash.
func normURL(link string) string {
	u, err := url.Parse(link)
	if err != nil {
		return strings.ToLower(link)
	}
	q := u.Query()
	for k := range q {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "utm_") || lk == "igsh" || lk == "igshid" || lk == "img_index" || lk == "si" || lk == "fbclid" {
			q.Del(k)
		}
	}
	u.RawQuery = q.Encode()
	u.Fragment = ""
	u.Host = strings.ToLower(u.Host)
	u.Scheme = strings.ToLower(u.Scheme)
	return strings.TrimRight(u.String(), "/")
}

// claim reports whether the link is new, and remembers it if so.
func claim(link string) bool {
	seen.Lock()
	defer seen.Unlock()
	now := time.Now()
	for k, exp := range seen.m {
		if exp.Before(now) {
			delete(seen.m, k)
		}
	}
	k := normURL(link)
	if _, ok := seen.m[k]; ok {
		return false
	}
	seen.m[k] = now.Add(cfg.DedupeTTL)
	return true
}

func forget(link string) {
	seen.Lock()
	defer seen.Unlock()
	delete(seen.m, normURL(link))
}

func isBotMessage(text string) bool {
	t := strings.TrimLeft(text, " \t\r\n")
	return strings.HasPrefix(t, Marker) ||
		strings.HasPrefix(t, strings.TrimSpace(PrefixOK)) ||
		strings.HasPrefix(t, strings.TrimSpace(PrefixNo))
}

// ---------------------------------------------------------------- queue

type job struct {
	link string
	info *MsgInfo
	t    Transport
	all  bool // not a link: the "!parse" command, split the ingredients of every recipe
}

// CmdParseAll, alone in a message in an allowed chat, splits the ingredients of every
// recipe already in Mealie (for those imported before the bot did this by itself).
const CmdParseAll = "!parse"

// One import at a time, with a pause in between: a burst of links must not hit the
// source site (or the AI provider) all at once.
var queue = make(chan job, 500)

func worker(ctx context.Context) {
	first := true
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-queue:
			if !first && !sleepCtx(ctx, cfg.ImportDelay) {
				return
			}
			first = false
			process(j)
		}
	}
}

func process(j job) {
	if j.all {
		processAll(j)
		return
	}
	split := cfg.ParseIngredients
	rec, err := importFn(j.link)
	var msg string
	switch {
	case err != nil:
		log.Printf("%s -> failed: %v", j.link, err)
		forget(j.link) // posting it again retries
		msg = PrefixNo + "Could not import " + j.link + "\n" + reason(err)
	case rec.Existing:
		log.Printf("%s -> already in Mealie: %s", j.link, rec.URL)
		msg = PrefixOK + shorten(rec.Name) + "\n" + rec.URL + "\n(already in Mealie)"
	case rec.Incomplete && rec.Ingredients > 0:
		log.Printf("%s -> %s (ingredients but no steps)", j.link, rec.URL)
		msg = PrefixNo + shorten(rec.Name) + "\nSaved with the ingredients, but no steps were found. Check it by hand:\n" + rec.URL
	case rec.Incomplete:
		log.Printf("%s -> %s (no instructions found)", j.link, rec.URL)
		msg = PrefixNo + "Saved, but Mealie found no recipe text. Check it by hand:\n" + rec.URL
	default:
		log.Printf("%s -> %s", j.link, rec.URL)
		msg = PrefixOK + shorten(rec.Name) + "\n" + rec.URL
		switch {
		case rec.Frames:
			msg += "\n(read from the video's pictures with AI, worth a quick check)"
		case rec.AI:
			msg += "\n(read with AI, worth a quick check)"
		}
	}
	if split && err == nil && !rec.Existing && !rec.Incomplete {
		msg += ingredientsLine(rec.Slug)
	}
	if err := j.t.Send(j.info, Marker+msg); err != nil {
		log.Printf("send failed: %v", err)
	}
}

// ingredientsLine splits the new recipe's ingredients and returns what to add to the
// reply: nothing when every line was split. A parser problem never hides the recipe.
func ingredientsLine(slug string) string {
	parsed, left, err := parseFn(slug)
	switch {
	case err != nil:
		log.Printf("%s: ingredients not split: %v", slug, err)
		return "\n(the ingredients were left as plain text: Mealie's parser failed)"
	case left > 0:
		log.Printf("%s: %d ingredients split, %d left as text", slug, parsed, left)
		return "\n(" + leftText(left) + ")"
	}
	return ""
}

func leftText(n int) string {
	if n == 1 {
		return "1 ingredient was left as plain text"
	}
	return strconv.Itoa(n) + " ingredients were left as plain text"
}

func processAll(j job) {
	recipes, lines, failed, err := parseAllFn()
	var msg string
	switch {
	case err != nil:
		log.Printf("%s failed: %v", CmdParseAll, err)
		msg = PrefixNo + "Could not go through the recipes.\n" + reason(err)
	default:
		log.Printf("%s: %d ingredients split in %d recipes, %d recipes failed", CmdParseAll, lines, recipes, failed)
		msg = PrefixOK + "Split " + strconv.Itoa(lines) + " ingredients in " + strconv.Itoa(recipes) + " recipes."
		if failed > 0 {
			msg += "\n" + strconv.Itoa(failed) + " recipes could not be done; see the bot's log."
		}
	}
	if err := j.t.Send(j.info, Marker+msg); err != nil {
		log.Printf("send failed: %v", err)
	}
}

func shorten(s string) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= maxName {
		return string(r)
	}
	return string(r[:maxName-1]) + "…"
}

func reason(err error) string {
	var he *httpError
	if errors.As(err, &he) {
		switch {
		case he.Code == 401 || he.Code == 403:
			return "Mealie refused the bot's API token."
		case he.Code == 429:
			return "Too many requests; post the link again in a while."
		case he.Detail != "":
			return "Mealie says: " + he.Detail
		}
		return "Mealie answered with an error (" + he.Error() + ")."
	}
	return "Mealie could not be reached."
}

// ---------------------------------------------------------------- handler

func handle(e *Envelope, t Transport) {
	info := extract(e)
	if info == nil || info.Text == "" {
		return
	}
	if info.Own && !cfg.ImportOwn {
		return
	}
	if !chatAllowed(info) {
		debugf("ignoring chat %s/%s", info.GroupID, info.Peer)
		return
	}
	if isBotMessage(info.Text) {
		debugf("skipping bot message")
		return
	}
	if strings.EqualFold(strings.TrimSpace(info.Text), CmdParseAll) {
		select {
		case queue <- job{info: info, t: t, all: true}:
		default:
			log.Printf("queue full, dropping %s", CmdParseAll)
		}
		return
	}
	for _, link := range findLinks(info.Text) {
		if !claim(link) {
			debugf("already seen %s", link)
			continue
		}
		select {
		case queue <- job{link: link, info: info, t: t}:
		default:
			forget(link)
			log.Printf("queue full, dropping %s", link)
		}
	}
}
