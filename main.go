package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nbd-wtf/go-nostr"
	"github.com/nbd-wtf/go-nostr/nip19"
	openai "github.com/sashabaranov/go-openai"
	"github.com/yagi-agent/yagi/engine"
	"github.com/yagi-agent/yagi/provider"
)

type contextKey string

const ctxKeyUserID contextKey = "userID"

const (
	maxSessionMessages = 100
	sessionExpiry      = 30 * time.Minute
)

type userSession struct {
	mu       sync.Mutex
	messages []openai.ChatCompletionMessage
	lastUsed time.Time
}

type sessionStore struct {
	mu       sync.Mutex
	sessions map[string]*userSession
	dataDir  string
}

func newSessionStore(dataDir string) *sessionStore {
	return &sessionStore{
		sessions: make(map[string]*userSession),
		dataDir:  dataDir,
	}
}

func (s *sessionStore) get(userID string) *userSession {
	s.mu.Lock()
	defer s.mu.Unlock()

	sess, ok := s.sessions[userID]
	if !ok {
		sess = &userSession{}
		msgs, err := loadSession(s.dataDir, userID)
		if err != nil {
			log.Printf("failed to load session for %s: %v", userID, err)
		} else {
			sess.messages = msgs
		}
		s.sessions[userID] = sess
	}
	sess.lastUsed = time.Now()
	return sess
}

func (s *sessionStore) gc() {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	for id, sess := range s.sessions {
		if now.Sub(sess.lastUsed) > sessionExpiry {
			delete(s.sessions, id)
		}
	}
}

func sessionFilePath(dataDir, userID string) string {
	h := sha256.Sum256([]byte(userID))
	name := fmt.Sprintf("%x.json", h[:16])
	return filepath.Join(dataDir, "sessions", name)
}

type sessionData struct {
	UserID    string                         `json:"user_id"`
	UpdatedAt string                         `json:"updated_at"`
	Messages  []openai.ChatCompletionMessage `json:"messages"`
}

func saveSession(dataDir, userID string, messages []openai.ChatCompletionMessage) error {
	dir := filepath.Join(dataDir, "sessions")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}

	filtered := make([]openai.ChatCompletionMessage, 0, len(messages))
	for _, m := range messages {
		if m.Role == openai.ChatMessageRoleSystem {
			continue
		}
		filtered = append(filtered, m)
	}
	if len(filtered) == 0 {
		return nil
	}

	filtered = truncateMessages(filtered, maxSessionMessages)

	sd := sessionData{
		UserID:    userID,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
		Messages:  filtered,
	}

	data, err := json.MarshalIndent(sd, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(sessionFilePath(dataDir, userID), data, 0600)
}

func loadSession(dataDir, userID string) ([]openai.ChatCompletionMessage, error) {
	data, err := os.ReadFile(sessionFilePath(dataDir, userID))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var sd sessionData
	if err := json.Unmarshal(data, &sd); err != nil {
		return nil, err
	}
	return sd.Messages, nil
}

func truncateMessages(msgs []openai.ChatCompletionMessage, max int) []openai.ChatCompletionMessage {
	if len(msgs) <= max {
		return msgs
	}
	msgs = msgs[len(msgs)-max:]
	for len(msgs) > 0 && msgs[0].Role != openai.ChatMessageRoleUser {
		msgs = msgs[1:]
	}
	return msgs
}

type memoryStore struct {
	mu      sync.Mutex
	dataDir string
}

func newMemoryStore(dataDir string) *memoryStore {
	return &memoryStore{dataDir: dataDir}
}

func (ms *memoryStore) path(userID string) string {
	return filepath.Join(ms.dataDir, "memory", userID+".json")
}

func (ms *memoryStore) load(userID string) (map[string]string, error) {
	data, err := os.ReadFile(ms.path(userID))
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	var m map[string]string
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return m, nil
}

func (ms *memoryStore) save(userID string, data map[string]string) error {
	dir := filepath.Join(ms.dataDir, "memory")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(ms.path(userID), b, 0600)
}

func (ms *memoryStore) set(userID, key, value string) error {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	m, err := ms.load(userID)
	if err != nil {
		return err
	}
	m[key] = value
	return ms.save(userID, m)
}

func (ms *memoryStore) get(userID, key string) (string, error) {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	m, err := ms.load(userID)
	if err != nil {
		return "", err
	}
	return m[key], nil
}

func (ms *memoryStore) delete(userID, key string) error {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	m, err := ms.load(userID)
	if err != nil {
		return err
	}
	delete(m, key)
	return ms.save(userID, m)
}

func (ms *memoryStore) list(userID string) (map[string]string, error) {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return ms.load(userID)
}

func (ms *memoryStore) asMarkdown(userID string) string {
	m, err := ms.load(userID)
	if err != nil || len(m) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("\n---\n## Learned Information\n")
	for k, v := range m {
		sb.WriteString("- ")
		sb.WriteString(k)
		sb.WriteString(": ")
		sb.WriteString(v)
		sb.WriteString("\n")
	}
	return sb.String()
}

func splitMessage(content string, limit int) []string {
	if len(content) <= limit {
		return []string{content}
	}

	var parts []string
	for len(content) > 0 {
		if len(content) <= limit {
			parts = append(parts, content)
			break
		}

		cut := limit
		if idx := strings.LastIndex(content[:cut], "\n"); idx > 0 {
			cut = idx + 1
		}

		parts = append(parts, content[:cut])
		content = content[cut:]
	}
	return parts
}

func main() {
	defaultDataDir := ""
	if home, err := os.UserHomeDir(); err == nil {
		defaultDataDir = filepath.Join(home, ".config", "yagi-nostr-bot")
	}

	nsec := flag.String("nsec", os.Getenv("NOSTR_PRIVATE_KEY"), "Bot's private key (hex or nsec format)")
	modelFlag := flag.String("model", os.Getenv("YAGI_MODEL"), "Provider/model (e.g. openai/gpt-4.1-nano)")
	apiKey := flag.String("key", "", "API key (overrides environment variable)")
	relayFlag := flag.String("relay", "wss://relay.damus.io,wss://nos.lol", "Comma-separated relay URLs")
	identityFile := flag.String("identity", "", "Path to identity file (default: <data>/IDENTITY.md)")
	dataDir := flag.String("data", defaultDataDir, "Data directory for session storage")
	flag.Parse()

	if *nsec == "" {
		log.Fatal("Private key is required: set NOSTR_PRIVATE_KEY or use -nsec")
	}

	sk := *nsec
	if strings.HasPrefix(sk, "nsec1") {
		_, v, err := nip19.Decode(sk)
		if err != nil {
			log.Fatalf("invalid nsec: %v", err)
		}
		sk = v.(string)
	}
	pk, err := nostr.GetPublicKey(sk)
	if err != nil {
		log.Fatalf("failed to derive public key: %v", err)
	}
	log.Printf("bot pubkey: %s", pk)

	if *modelFlag == "" {
		*modelFlag = "openai/gpt-4.1-nano"
	}

	providerName, modelName, ok := strings.Cut(*modelFlag, "/")
	if !ok {
		log.Fatalf("Invalid model format: %s (use provider/model)", *modelFlag)
	}

	p := provider.Find(providerName, provider.DefaultProviders)
	if p == nil {
		log.Fatalf("Unknown provider: %s", providerName)
	}

	key := *apiKey
	if key == "" && p.EnvKey != "" {
		key = os.Getenv(p.EnvKey)
	}

	client := provider.NewClient(p, key)

	for _, env := range os.Environ() {
		if strings.HasSuffix(env, "_API_KEY") {
			parts := strings.SplitN(env, "=", 2)
			if len(parts) == 2 {
				os.Unsetenv(parts[0])
			}
		}
	}
	os.Unsetenv("NOSTR_PRIVATE_KEY")

	idPath := *identityFile
	if idPath == "" {
		idPath = filepath.Join(*dataDir, "IDENTITY.md")
	}
	var systemPrompt string
	if data, err := os.ReadFile(idPath); err == nil {
		systemPrompt = string(data)
	} else if !os.IsNotExist(err) {
		log.Printf("Warning: failed to read identity file: %v", err)
	}

	mem := newMemoryStore(*dataDir)

	eng := engine.New(engine.Config{
		Client: client,
		Model:  modelName,
		SystemMessage: func(skill string) string {
			return systemPrompt
		},
	})

	eng.RegisterTool("saveMemoryEntry", "Save information to memory. Use this when user wants to remember something.", json.RawMessage(`{
		"type": "object",
		"properties": {
			"key": {
				"type": "string",
				"description": "A short identifier for what to remember (e.g., 'user_name', 'favorite_language')"
			},
			"value": {
				"type": "string",
				"description": "The information to remember"
			}
		},
		"required": ["key", "value"]
	}`), func(ctx context.Context, args string) (string, error) {
		userID := ctx.Value(ctxKeyUserID).(string)
		var req struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		}
		if err := json.Unmarshal([]byte(args), &req); err != nil {
			return "", err
		}
		if err := mem.set(userID, req.Key, req.Value); err != nil {
			return "", err
		}
		return "Saved", nil
	}, true)

	eng.RegisterTool("getMemoryEntry", "Retrieve information from memory.", json.RawMessage(`{
		"type": "object",
		"properties": {
			"key": {
				"type": "string",
				"description": "The identifier of the information to recall"
			}
		},
		"required": ["key"]
	}`), func(ctx context.Context, args string) (string, error) {
		userID := ctx.Value(ctxKeyUserID).(string)
		var req struct {
			Key string `json:"key"`
		}
		if err := json.Unmarshal([]byte(args), &req); err != nil {
			return "", err
		}
		return mem.get(userID, req.Key)
	}, true)

	eng.RegisterTool("deleteMemoryEntry", "Delete information from memory.", json.RawMessage(`{
		"type": "object",
		"properties": {
			"key": {
				"type": "string",
				"description": "The identifier of the information to forget"
			}
		},
		"required": ["key"]
	}`), func(ctx context.Context, args string) (string, error) {
		userID := ctx.Value(ctxKeyUserID).(string)
		var req struct {
			Key string `json:"key"`
		}
		if err := json.Unmarshal([]byte(args), &req); err != nil {
			return "", err
		}
		if err := mem.delete(userID, req.Key); err != nil {
			return "", err
		}
		return "Deleted", nil
	}, true)

	eng.RegisterTool("listMemoryEntries", "List all saved information.", json.RawMessage(`{
		"type": "object",
		"properties": {}
	}`), func(ctx context.Context, args string) (string, error) {
		userID := ctx.Value(ctxKeyUserID).(string)
		m, err := mem.list(userID)
		if err != nil {
			return "", err
		}
		if len(m) == 0 {
			return "{}", nil
		}
		b, err := json.Marshal(m)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}, true)

	store := newSessionStore(*dataDir)

	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			store.gc()
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	relayURLs := strings.Split(*relayFlag, ",")
	var relays []*nostr.Relay
	for _, url := range relayURLs {
		url = strings.TrimSpace(url)
		relay, err := nostr.RelayConnect(ctx, url)
		if err != nil {
			log.Printf("failed to connect to %s: %v", url, err)
			continue
		}
		relays = append(relays, relay)
		log.Printf("connected to %s", url)
	}

	if len(relays) == 0 {
		log.Fatal("failed to connect to any relay")
	}

	now := nostr.Now()
	filters := []nostr.Filter{{
		Kinds: []int{nostr.KindTextNote},
		Tags:  nostr.TagMap{"p": []string{pk}},
		Since: &now,
	}}

	// Track bot's own event IDs to detect replies
	var botEventsMu sync.Mutex
	botEventIDs := make(map[string]struct{})

	for _, relay := range relays {
		sub, err := relay.Subscribe(ctx, filters)
		if err != nil {
			log.Printf("failed to subscribe on %s: %v", relay.URL, err)
			continue
		}

		go func(relay *nostr.Relay, sub *nostr.Subscription) {
			for ev := range sub.Events {
				if ev.PubKey == pk {
					continue
				}

				// Check if this event is a reply to one of the bot's posts
				isMention := false
				for _, tag := range ev.Tags {
					if len(tag) >= 2 && tag[0] == "p" && tag[1] == pk {
						isMention = true
						break
					}
				}
				if !isMention {
					isReplyToBot := false
					botEventsMu.Lock()
					for _, tag := range ev.Tags {
						if len(tag) >= 2 && tag[0] == "e" {
							if _, ok := botEventIDs[tag[1]]; ok {
								isReplyToBot = true
								break
							}
						}
					}
					botEventsMu.Unlock()
					if !isReplyToBot {
						continue
					}
				}

				content := ev.Content
				if content == "" {
					continue
				}

				sess := store.get(ev.PubKey)
				sess.mu.Lock()

				sess.messages = append(sess.messages, engine.UserMessage(content)...)

				chatMsgs := sess.messages
				if memMd := mem.asMarkdown(ev.PubKey); memMd != "" {
					sysContent := systemPrompt + memMd
					chatMsgs = append([]openai.ChatCompletionMessage{{
						Role:    openai.ChatMessageRoleSystem,
						Content: sysContent,
					}}, chatMsgs...)
				}

				chatCtx := context.WithValue(context.Background(), ctxKeyUserID, ev.PubKey)
				reply, updatedMsgs, err := eng.Chat(chatCtx, chatMsgs, engine.ChatOptions{})
				if err != nil {
					log.Printf("engine error: %v", err)
					sess.mu.Unlock()
					continue
				}
				filtered := updatedMsgs
				if len(filtered) > 0 && filtered[0].Role == openai.ChatMessageRoleSystem {
					filtered = filtered[1:]
				}
				sess.messages = filtered

				if err := saveSession(store.dataDir, ev.PubKey, sess.messages); err != nil {
					log.Printf("failed to save session for %s: %v", ev.PubKey, err)
				}

				sess.mu.Unlock()

				if reply == "" {
					reply = "(応答なし)"
				}

				rootID := ""
				for _, tag := range ev.Tags {
					if len(tag) >= 4 && tag[0] == "e" && tag[3] == "root" {
						rootID = tag[1]
						break
					}
				}
				if rootID == "" {
					rootID = ev.ID
				}

				tags := nostr.Tags{
					{"e", rootID, "", "root"},
					{"e", ev.ID, "", "reply"},
					{"p", ev.PubKey},
				}

				replyEv := nostr.Event{
					PubKey:    pk,
					CreatedAt: nostr.Now(),
					Kind:      nostr.KindTextNote,
					Tags:      tags,
					Content:   reply,
				}
				replyEv.Sign(sk)

				// Track this bot event so replies to it are detected
				botEventsMu.Lock()
				botEventIDs[replyEv.ID] = struct{}{}
				botEventsMu.Unlock()

				for _, r := range relays {
					if err := r.Publish(ctx, replyEv); err != nil {
						log.Printf("failed to publish to %s: %v", r.URL, err)
					}
				}
			}
		}(relay, sub)
	}

	log.Println("yagi-nostr-bot is running. Press Ctrl+C to stop.")

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig

	log.Println("Shutting down...")
	cancel()
	for _, relay := range relays {
		relay.Close()
	}
}
