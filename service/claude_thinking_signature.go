package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/cachex"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/samber/hot"
)

// Claude thinking signature ledger.
//
// Some upstreams accept a replayed thinking block whose signature was tampered with,
// forged, or issued by another site, and answer 200 where the official API answers 400.
// The gateway cannot verify Anthropic's signature itself, so it keeps a ledger of every
// signature it has delivered to a client on a Claude Messages response. A channel with
// verification enabled only forwards thinking blocks whose signature is byte-identical
// to a ledger entry; anything else is rejected with the official error text.
//
// Every Claude Messages response is recorded, regardless of the per-channel switch, so a
// conversation started on one channel can continue on a verifying channel.
//
// The ledger lives in Redis when it is enabled; otherwise it is per-process memory, which
// is lost on restart and not shared between instances. Multi-instance deployments must
// use Redis or legitimate replays will be rejected after the conversation moves nodes.
const (
	claudeThinkingSignatureNamespace      = "new-api:claude_thinking_signature:v1"
	claudeThinkingSignatureTTL            = 7 * 24 * time.Hour
	claudeThinkingSignatureMemoryCapacity = 200_000
	// A non-stream Claude response larger than this is not inspected.
	claudeThinkingSignatureMaxJSONBody = 32 << 20
	// An SSE line longer than this is dropped instead of buffered.
	claudeThinkingSignatureMaxSSELine = 8 << 20
)

var (
	claudeThinkingSignatureCacheOnce sync.Once
	claudeThinkingSignatureCache     *cachex.HybridCache[string]
)

func getClaudeThinkingSignatureCache() *cachex.HybridCache[string] {
	claudeThinkingSignatureCacheOnce.Do(func() {
		claudeThinkingSignatureCache = cachex.NewHybridCache[string](cachex.HybridCacheConfig[string]{
			Namespace: cachex.Namespace(claudeThinkingSignatureNamespace),
			Redis:     common.RDB,
			RedisEnabled: func() bool {
				return common.RedisEnabled && common.RDB != nil
			},
			RedisCodec: cachex.StringCodec{},
			Memory: func() *hot.HotCache[string, string] {
				return hot.NewHotCache[string, string](hot.LRU, claudeThinkingSignatureMemoryCapacity).
					WithTTL(claudeThinkingSignatureTTL).
					WithJanitor().
					Build()
			},
		})
	})
	return claudeThinkingSignatureCache
}

func claudeThinkingSignatureLedgerKey(signature string) string {
	sum := sha256.Sum256([]byte(signature))
	return hex.EncodeToString(sum[:])
}

// claudeConversationDigests returns, for every k in [0, len(messages)], a digest of the
// conversation prefix a thinking block in messages[k] is bound to: the top-level system
// prompt, the tools, and messages[:k] (the official binding scope).
//
// The prefix is canonicalized so that legitimate client re-serialization does not break
// the binding: cache_control markers are dropped (clients move breakpoints every turn),
// string content is expanded to a single text block, and the text of earlier thinking
// blocks is ignored (the official API ignores it too; only the signature matters).
func claudeConversationDigests(request map[string]any) ([]string, error) {
	messages, _ := request["messages"].([]any)
	digester := sha256.New()
	writeFrame := func(h hash.Hash, value any) error {
		data, err := common.Marshal(canonicalClaudeConversationValue(value))
		if err != nil {
			return err
		}
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(data)))
		h.Write(size[:])
		h.Write(data)
		return nil
	}
	if err := writeFrame(digester, normalizeClaudeContent(request["system"])); err != nil {
		return nil, err
	}
	if err := writeFrame(digester, request["tools"]); err != nil {
		return nil, err
	}
	digests := make([]string, 0, len(messages)+1)
	digests = append(digests, hex.EncodeToString(digester.Sum(nil)))
	for _, message := range messages {
		if err := writeFrame(digester, message); err != nil {
			return nil, err
		}
		digests = append(digests, hex.EncodeToString(digester.Sum(nil)))
	}
	return digests, nil
}

func normalizeClaudeContent(content any) any {
	text, ok := content.(string)
	if !ok {
		return content
	}
	return []any{map[string]any{"type": "text", "text": text}}
}

func canonicalClaudeConversationValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		isThinking := typed["type"] == "thinking"
		result := make(map[string]any, len(typed))
		for key, item := range typed {
			if key == "cache_control" || (isThinking && key == "thinking") {
				continue
			}
			if key == "content" {
				item = normalizeClaudeContent(item)
			}
			result[key] = canonicalClaudeConversationValue(item)
		}
		return result
	case []any:
		result := make([]any, len(typed))
		for i, item := range typed {
			result[i] = canonicalClaudeConversationValue(item)
		}
		return result
	default:
		return value
	}
}

func newClaudeThinkingSignatureError(message string) *types.NewAPIError {
	return types.WithClaudeError(types.ClaudeError{
		Type:    "invalid_request_error",
		Message: message,
	}, http.StatusBadRequest, types.ErrOptionWithSkipRetry(), types.ErrOptionWithoutMask())
}

// VerifyClaudeThinkingSignatures rejects a Claude Messages request that replays a
// thinking block whose signature this gateway never issued, using the same error text
// the official API returns. With bindConversation it also rejects a genuine signature
// replayed after the conversation prefix before it was changed.
func VerifyClaudeThinkingSignatures(requestBody []byte, bindConversation bool) *types.NewAPIError {
	if !bytes.Contains(requestBody, []byte(`"thinking"`)) {
		return nil
	}
	var request map[string]any
	if err := common.Unmarshal(requestBody, &request); err != nil {
		return nil
	}
	messages, _ := request["messages"].([]any)
	var digests []string
	for i, rawMessage := range messages {
		message, ok := rawMessage.(map[string]any)
		if !ok || message["role"] != "assistant" {
			continue
		}
		blocks, ok := message["content"].([]any)
		if !ok {
			continue
		}
		for j, rawBlock := range blocks {
			block, ok := rawBlock.(map[string]any)
			if !ok || block["type"] != "thinking" {
				continue
			}
			rawSignature, present := block["signature"]
			if !present {
				return newClaudeThinkingSignatureError(fmt.Sprintf("messages.%d.content.%d.thinking.signature: Field required", i, j))
			}
			invalidMessage := fmt.Sprintf("messages.%d.content.%d: Invalid `signature` in `thinking` block", i, j)
			signature, _ := rawSignature.(string)
			if signature == "" {
				return newClaudeThinkingSignatureError(invalidMessage)
			}
			issuedDigest, found, err := getClaudeThinkingSignatureCache().Get(claudeThinkingSignatureLedgerKey(signature))
			if err != nil {
				// A ledger outage must not turn every thinking conversation into a 400.
				common.SysError(fmt.Sprintf("claude thinking signature ledger lookup failed, skipping verification: %v", err))
				return nil
			}
			if !found {
				return newClaudeThinkingSignatureError(invalidMessage)
			}
			if !bindConversation {
				continue
			}
			if digests == nil {
				digests, err = claudeConversationDigests(request)
				if err != nil {
					return nil
				}
			}
			if digests[i] != issuedDigest {
				return newClaudeThinkingSignatureError(invalidMessage + ". The block is bound to a different conversation.")
			}
		}
	}
	return nil
}

// ClaudeThinkingSignatureRecorder wraps the client response writer of a Claude Messages
// relay and records every thinking signature it delivers. A signature is recorded
// before the bytes that complete it are forwarded, so the client can never replay a
// block the ledger does not know yet.
type ClaudeThinkingSignatureRecorder struct {
	gin.ResponseWriter

	requestBody      []byte
	conversation     string
	conversationRead bool

	modeDecided bool
	stream      bool
	disabled    bool

	pending          []byte
	streamSignatures map[int]*strings.Builder

	jsonBody bytes.Buffer
	jsonDone bool
}

func NewClaudeThinkingSignatureRecorder(writer gin.ResponseWriter, requestBody []byte) *ClaudeThinkingSignatureRecorder {
	return &ClaudeThinkingSignatureRecorder{
		ResponseWriter:   writer,
		requestBody:      requestBody,
		streamSignatures: make(map[int]*strings.Builder),
	}
}

func (r *ClaudeThinkingSignatureRecorder) Write(data []byte) (int, error) {
	r.observe(data)
	return r.ResponseWriter.Write(data)
}

func (r *ClaudeThinkingSignatureRecorder) WriteString(s string) (int, error) {
	r.observe([]byte(s))
	return r.ResponseWriter.WriteString(s)
}

func (r *ClaudeThinkingSignatureRecorder) observe(data []byte) {
	if r.disabled || len(data) == 0 {
		return
	}
	if !r.modeDecided {
		trimmed := bytes.TrimSpace(data)
		if len(trimmed) == 0 {
			return
		}
		r.modeDecided = true
		r.stream = trimmed[0] != '{'
	}
	if r.stream {
		r.observeStream(data)
		return
	}
	if r.jsonDone {
		return
	}
	if r.jsonBody.Len()+len(data) > claudeThinkingSignatureMaxJSONBody {
		r.disabled = true
		r.jsonBody = bytes.Buffer{}
		return
	}
	r.jsonBody.Write(data)
	if !bytes.HasSuffix(bytes.TrimSpace(r.jsonBody.Bytes()), []byte("}")) {
		return
	}
	var response struct {
		Content []struct {
			Type      string `json:"type"`
			Signature string `json:"signature"`
		} `json:"content"`
	}
	if err := common.Unmarshal(r.jsonBody.Bytes(), &response); err != nil {
		return
	}
	r.jsonDone = true
	r.jsonBody = bytes.Buffer{}
	for _, block := range response.Content {
		if block.Type == "thinking" {
			r.record(block.Signature)
		}
	}
}

func (r *ClaudeThinkingSignatureRecorder) observeStream(data []byte) {
	r.pending = append(r.pending, data...)
	for {
		end := bytes.IndexByte(r.pending, '\n')
		if end < 0 {
			break
		}
		r.observeStreamLine(bytes.TrimRight(r.pending[:end], "\r"))
		r.pending = r.pending[end+1:]
	}
	if len(r.pending) > claudeThinkingSignatureMaxSSELine {
		r.pending = nil
		return
	}
	if len(r.pending) == 0 {
		r.pending = nil
		return
	}
	r.pending = append([]byte(nil), r.pending...)
}

func (r *ClaudeThinkingSignatureRecorder) observeStreamLine(line []byte) {
	if !bytes.HasPrefix(line, []byte("data:")) {
		return
	}
	payload := bytes.TrimSpace(line[len("data:"):])
	isThinkingStart := bytes.Contains(payload, []byte("content_block_start")) && bytes.Contains(payload, []byte(`"thinking"`))
	isSignatureDelta := bytes.Contains(payload, []byte("signature_delta"))
	isBlockStop := len(r.streamSignatures) > 0 && bytes.Contains(payload, []byte("content_block_stop"))
	if !isThinkingStart && !isSignatureDelta && !isBlockStop {
		return
	}
	var event struct {
		Type         string `json:"type"`
		Index        int    `json:"index"`
		ContentBlock *struct {
			Type      string `json:"type"`
			Signature string `json:"signature"`
		} `json:"content_block"`
		Delta *struct {
			Type      string `json:"type"`
			Signature string `json:"signature"`
		} `json:"delta"`
	}
	if err := common.Unmarshal(payload, &event); err != nil {
		return
	}
	switch event.Type {
	case "content_block_start":
		if event.ContentBlock == nil || event.ContentBlock.Type != "thinking" {
			return
		}
		builder := &strings.Builder{}
		builder.WriteString(event.ContentBlock.Signature)
		r.streamSignatures[event.Index] = builder
	case "content_block_delta":
		builder, ok := r.streamSignatures[event.Index]
		if ok && event.Delta != nil && event.Delta.Type == "signature_delta" {
			builder.WriteString(event.Delta.Signature)
		}
	case "content_block_stop":
		builder, ok := r.streamSignatures[event.Index]
		if !ok {
			return
		}
		delete(r.streamSignatures, event.Index)
		r.record(builder.String())
	}
}

func (r *ClaudeThinkingSignatureRecorder) record(signature string) {
	if signature == "" {
		return
	}
	if !r.conversationRead {
		r.conversationRead = true
		var request map[string]any
		if err := common.Unmarshal(r.requestBody, &request); err == nil {
			if digests, err := claudeConversationDigests(request); err == nil {
				r.conversation = digests[len(digests)-1]
			}
		}
	}
	err := getClaudeThinkingSignatureCache().SetWithTTL(claudeThinkingSignatureLedgerKey(signature), r.conversation, claudeThinkingSignatureTTL)
	if err != nil {
		common.SysError(fmt.Sprintf("failed to record claude thinking signature: %v", err))
	}
}
