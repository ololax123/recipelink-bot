# recipelink-bot — Signal links into Mealie

A tiny Docker container, written in Go, that listens to your signal-cli
container. When someone posts a link in a chat you have allowed, it asks
[Mealie](https://mealie.io) to import the recipe and replies in the same chat,
quoting the message, with the link to the new recipe:

> 🍽 Crispy smashed potatoes with whipped feta
> https://mealie.example.com/g/home/r/crispy-smashed-potatoes

If the import fails, or Mealie saved a page but found no recipe text in it, the
reply says so instead.

The bot only delivers the link. Reading the page, downloading a video and
using AI are all Mealie's job, so a link works here exactly as well as it does
in Mealie's own "Import from URL".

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
| `INCLUDE_TAGS` | `0` | Let Mealie create tags and categories from the source |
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

## GitHub build pipeline

`.github/workflows/docker.yml` runs on every push and pull request:

1. **test** — `gofmt`, `go vet`, and `go test -race`: unit tests, the Mealie
   client against a fake Mealie, and end-to-end tests against a fake
   signal-cli-rest-api (websocket) and a fake `signal-cli daemon --tcp`
2. **build** — static binary on a `scratch` image (just the binary + CA certs,
   runs as non-root), for amd64, arm64 and arm/v7, pushed to GitHub Container
   Registry. Pull requests build but don't push.

Tags: `latest` (main branch), `sha-abc1234` (every commit), and `1.2.3` / `1.2`
when you push a git tag like `v1.2.3`.

## Local development

```sh
go test -race ./...
go build -o recipelink-bot . && SIGNAL_NUMBER=+358... SIGNAL_URL=http://localhost:8080 \
  ALLOWED_CHATS=group.xxx MEALIE_URL=https://mealie.example.com MEALIE_TOKEN=... ./recipelink-bot
```
