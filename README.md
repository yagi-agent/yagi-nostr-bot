# yagi-nostr-bot

A Nostr bot wrapper for [yagi](https://github.com/yagi-agent/yagi).

Directly imports yagi's `engine` package as a Go library — no subprocess required.

## Setup

### 1. Build

```bash
go build -o yagi-nostr-bot
```

### 2. Configure profile

Clone [yagi-profiles](https://github.com/yagi-agent/yagi-profiles) into the data directory:

```bash
git clone https://github.com/yagi-agent/yagi-profiles ~/.config/yagi-nostr-bot
```

This provides `IDENTITY.md` and other configuration files. The bot reads `IDENTITY.md` from the data directory as the system prompt.

### 3. Run

```bash
export NOSTR_PRIVATE_KEY="nsec1..."
./yagi-nostr-bot -model openai/gpt-4.1-nano
```

## Data Directory

Default: `~/.config/yagi-nostr-bot/`

```
~/.config/yagi-nostr-bot/
├── IDENTITY.md          # System prompt (from yagi-profiles)
├── sessions/            # Per-user conversation history
│   └── <hash>.json
└── memory/              # Per-user learned information
    └── <pubkey>.json
```

## Options

| Flag | Env Var | Default | Description |
|------|---------|---------|-------------|
| `-nsec` | `NOSTR_PRIVATE_KEY` | | Bot's private key in hex or nsec format (required) |
| `-model` | `YAGI_MODEL` | `openai/gpt-4.1-nano` | Provider/model |
| `-key` | | | API key (overrides env var) |
| `-relay` | | `wss://relay.damus.io,wss://nos.lol` | Comma-separated relay URLs |
| `-identity` | | `<data>/IDENTITY.md` | Path to identity file |
| `-data` | | `~/.config/yagi-nostr-bot` | Data directory |

## Trigger

The bot responds to kind:1 text note events that mention the bot's public key (via NIP-10 `p` tags).

Replies are published as kind:1 events with proper NIP-10 reply tags (`e` root, `e` reply, `p` tags).

## Docker

### Build

```bash
docker build -t yagi-nostr-bot .
```

### Run

```bash
docker run -it --rm -e NOSTR_PRIVATE_KEY -e YAGI_MODEL -e XXX_API_KEY ghcr.io/mattn/yagi-nostr-bot -data /tmp/data/yagi-profiles
```

- `NOSTR_PRIVATE_KEY`: Bot's private key (nsec or hex)
- `YAGI_MODEL`: Model to use (e.g. openai/gpt-4.1-nano)
- `-data /tmp/data/yagi-profiles`: Path to profile data
