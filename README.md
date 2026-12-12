# recipelink-bot — Signal links into Mealie

A tiny Docker container, written in Go, that listens to your signal-cli
container. When someone posts a link in a chat you have allowed, it asks
[Mealie](https://mealie.io) to import the recipe and replies in the same chat,
quoting the message, with the link to the new recipe:

> 🍽 Crispy smashed potatoes with whipped feta
> https://mealie.example.com/g/home/r/crispy-smashed-potatoes

Each link goes through up to three steps and stops as soon as one gives a recipe
with steps:

1. **Mealie's normal import** from the link.
2. **Mealie's AI import** with the link. For a video this listens to what is said
   in it (speech to text).
3. **Pictures from the video.** If the AI found no steps, the bot downloads the
   video with `yt-dlp`, grabs evenly spaced frames with `ffmpeg` and gives them to
   Mealie's AI import. This reads recipes that are only shown as text on screen.

The best result is kept, and the bot removes its own weaker attempts, so you get
one recipe, not three. The reply says when AI or the video's pictures were used.
If nothing works, it says what the normal import reported.

Steps 2 and 3 need an AI provider set up in Mealie (`OPENAI_API_KEY` etc. on the
Mealie container). Step 3 needs a model that can read pictures. Reading
the pictures, like step 2, is Mealie's job: the bot only fetches the frames.

Built the same way as [musiclink-bot](https://github.com/ololax123/musiclink-bot)
and can read from the same signal-cli container.

## Quick start

1. In Mealie, create an API token (profile → API tokens) for the user the
   recipes should belong to.
2. Find the group's ID: `curl http://<signal>:8080/v1/groups/+358XXXXXXXXX`
3. Edit `docker-compose.yml`:
   - `SIGNAL_URL`, `SIGNAL_NUMBER`, `networks.signal.name` → your signal container
   - `ALLOWED_CHATS` → the group ID from step 2
   - `MEALIE_URL`, `MEALIE_TOKEN`
4. ```sh
   docker compose up -d
   docker logs -f recipelink-bot
   ```

## Settings

| Variable | Default | Meaning |
|---|---|---|
| `ALLOWED_CHATS` | *(required)* | Comma-separated group IDs and/or numbers (numbers apply to 1:1 chats). Group IDs can be the internal ID or the REST API's `group.xxx` form. Every link in these chats is imported, so there is no "all chats" setting |
| `MEALIE_URL` | *(required)* | Mealie's address, e.g. `https://mealie.example.com` |
| `MEALIE_TOKEN` / `MEALIE_TOKEN_FILE` | *(required)* | A Mealie API token, or a file that holds one |
| `IMPORT_DELAY` | `20` | Seconds between two imports. Links are imported one at a time |
| `DEDUPE_TTL` | `86400` | Seconds a link is remembered, so posting it twice makes one recipe. Kept in memory: a restart forgets it |
| `IMPORT_OWN` | `1` | Also import links you send yourself (when the bot runs on your own number) |
| `SKIP_EXISTING` | `1` | Before importing, ask Mealie whether it already has a complete recipe from this link, and reply with that one. Saves the import and its AI calls on reposts |
| `AI_FALLBACK` | `1` | When the normal import fails or finds no recipe, try Mealie's AI import (step 2). Set `0` to turn off steps 2 and 3 (for example if Mealie has no AI provider) |
| `FRAME_FALLBACK` | `1` | Step 3: when the AI import found no steps, download the video and give frames from it to the AI import. Set `0` to turn off |
| `FRAMES` | `10` | How many frames to take from a video (1-30). More frames read more text but cost more AI time |
| `INCLUDE_TAGS` | `0` | Let Mealie create tags and categories from the source |
| `PARSE_INGREDIENTS` | `1` | After an import, split each ingredient line into amount, unit, food and note with Mealie's parser, and create the foods and units Mealie doesn't have yet. `0` leaves the lines as text |
| `INGREDIENT_PARSER` | `openai` | Which of Mealie's parsers to use: `openai` (needs an AI provider in Mealie), `nlp` or `brute` |
| `REPLY_AS_QUOTE` | `1` | Quote the original message |
| `LOG_LEVEL` | `INFO` | `DEBUG` for more detail |
| `SIGNAL_BACKEND`, `SIGNAL_URL`, `SIGNAL_NUMBER`, `REST_RECEIVE`, `SIGNAL_HOST`, `SIGNAL_PORT` | | Same as musiclink-bot, see the table below |

## Which signal-cli container do you have?

| Your container | Settings |
|---|---|
| **bbernhard/signal-cli-rest-api**, `MODE=json-rpc` (recommended) | `SIGNAL_BACKEND=rest`, `REST_RECEIVE=ws` |
| bbernhard/signal-cli-rest-api, `MODE=normal` or `native` | `SIGNAL_BACKEND=rest`, `REST_RECEIVE=poll` |
| Plain signal-cli running `daemon --tcp 0.0.0.0:7583` | `SIGNAL_BACKEND=jsonrpc`, `SIGNAL_HOST=<container>`, `SIGNAL_PORT=7583` |

⚠️ With `poll`, the bot *consumes* incoming messages. If something else also
reads from the same container, use `MODE=json-rpc` + `ws`, where every
websocket listener gets every message.

## What it does with a message

1. Ignores chats that are not in `ALLOWED_CHATS`.
2. Ignores its own replies (they start with an invisible marker) and links to
   Mealie itself, so a posted recipe link is not imported again.
3. Takes every other `http(s)` link in the message. The same link shared twice
   (also with different tracking parameters such as `igsh` or `utm_*`) is
   imported once.
4. Imports the links one at a time with `IMPORT_DELAY` between them, and
   replies once per link.

A failed import is forgotten straight away, so posting the link again retries it.
The AI steps are not tried when Mealie refuses the token, rate-limits the bot
or cannot be reached, since the AI import would fail the same way.

**Video download limits:** videos over 10 minutes or 150 MB are skipped, and the
download and frame step gives up after 4 minutes. `yt-dlp` comes from the Alpine
package, and sites such as TikTok change often, so a download that stops working
usually needs a newer image (rebuild or pull). The image is much bigger than the
bot alone because of `ffmpeg`; use `FRAME_FALLBACK=0` and a build without it if
you do not want that.

## Ingredients

Mealie imports every ingredient as one line of text ("432 g water, at 35°C"). After a
successful import the bot asks Mealie's ingredient parser to split each line (amount 432,
unit gram, food water, note "at 35°C") and saves that on the recipe.

- Foods and units Mealie doesn't know are created. Seeding Mealie's own lists first
  (Settings → Data Management → Seed) gives the parser more to match against, so fewer
  near-duplicates appear.
- A line the parser finds no food in stays as text, and the reply says how many did.
- An amount given as a range keeps the range in the note ("(½–1)"), because Mealie stores
  one number.
- If the parser fails, the recipe stays as imported and the reply says so.

For recipes that were imported earlier, send `!parse` alone in an allowed chat: the bot
goes through every recipe in Mealie and splits what is still text. Lines that already
have a food are skipped, so it is safe to send again.

## GitHub build pipeline

`.github/workflows/docker.yml` runs on every push and pull request:

1. **test** — `gofmt`, `go vet`, and `go test -race`: unit tests, the Mealie
   client against a fake Mealie, and end-to-end tests against a fake
   signal-cli-rest-api (websocket) and a fake `signal-cli daemon --tcp`
2. **build** — static binary on an Alpine image (the binary, CA certs, `yt-dlp` and
   `ffmpeg`; runs as non-root), for amd64, arm64 and arm/v7, pushed to GitHub Container
   Registry. Pull requests build but don't push.

Tags: `latest` (main branch), `sha-abc1234` (every commit), and `1.2.3` / `1.2`
when you push a git tag like `v1.2.3`.

## Local development

```sh
go test -race ./...
go build -o recipelink-bot . && SIGNAL_NUMBER=+358... SIGNAL_URL=http://localhost:8080 \
  ALLOWED_CHATS=group.xxx MEALIE_URL=https://mealie.example.com MEALIE_TOKEN=... ./recipelink-bot
```
