package service

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const thinkingSignatureFirstQuestion = "一个袋子里有 3 个红球和 5 个蓝球，随机取出 2 个，都是红球的概率？"

func issueThinkingSignatureViaStream(t *testing.T, requestBody string, signatureParts ...string) string {
	t.Helper()
	recorderCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	recorder := NewClaudeThinkingSignatureRecorder(recorderCtx.Writer, []byte(requestBody))

	events := []string{
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"content\":[]}}\n\n",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"先算组合数\"}}\n\n",
	}
	for _, part := range signatureParts {
		events = append(events, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\""+part+"\"}}\n\n")
	}
	events = append(events, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")

	// Split writes across line boundaries the way a proxy may flush them.
	stream := strings.Join(events, "")
	for len(stream) > 0 {
		size := 37
		if size > len(stream) {
			size = len(stream)
		}
		_, err := recorder.WriteString(stream[:size])
		require.NoError(t, err)
		stream = stream[size:]
	}
	return strings.Join(signatureParts, "")
}

func thinkingReplayBody(t *testing.T, firstQuestion string, block map[string]any) []byte {
	t.Helper()
	body, err := common.Marshal(map[string]any{
		"model":      "claude-sonnet-5-5",
		"max_tokens": 1024,
		"system":     "You are helpful.",
		"messages": []any{
			map[string]any{"role": "user", "content": firstQuestion},
			map[string]any{"role": "assistant", "content": []any{
				block,
				map[string]any{"type": "text", "text": "好的，我来分析这道题。"},
			}},
			map[string]any{"role": "user", "content": "顺便问一个不相关的问题：7 和 12 的最小公倍数是多少？"},
		},
	})
	require.NoError(t, err)
	return body
}

func claudeErrorMessage(t *testing.T, err *types.NewAPIError) string {
	t.Helper()
	require.NotNil(t, err)
	assert.Equal(t, 400, err.StatusCode)
	assert.True(t, types.IsSkipRetryError(err))
	claudeErr := err.ToClaudeError()
	assert.Equal(t, "invalid_request_error", claudeErr.Type)
	return claudeErr.Message
}

func TestVerifyClaudeThinkingSignaturesRejectsTamperedReplays(t *testing.T) {
	issueRequest := `{"model":"claude-sonnet-5-5","max_tokens":4096,"system":"You are helpful.","messages":[{"role":"user","content":"` + thinkingSignatureFirstQuestion + `"}]}`
	signature := issueThinkingSignatureViaStream(t, issueRequest, "EqQBCkgIBhABGAIiQL1", "tamperTestSignatureXYZ0123456789+/==")
	mid := len(signature) / 2

	tests := []struct {
		name      string
		signature any
		omit      bool
		expected  string
	}{
		{name: "original replay", signature: signature},
		{name: "one byte changed in the middle", signature: signature[:mid] + "A" + signature[mid+1:], expected: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "last byte changed", signature: signature[:len(signature)-1] + "A", expected: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "short string", signature: "abcd", expected: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "empty", signature: "", expected: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "not a string", signature: 42, expected: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "missing", omit: true, expected: "messages.1.content.0.thinking.signature: Field required"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block := map[string]any{"type": "thinking", "thinking": "先算组合数"}
			if !tt.omit {
				block["signature"] = tt.signature
			}
			err := VerifyClaudeThinkingSignatures(thinkingReplayBody(t, thinkingSignatureFirstQuestion, block), false)
			if tt.expected == "" {
				assert.Nil(t, err)
				return
			}
			assert.Equal(t, tt.expected, claudeErrorMessage(t, err))
		})
	}
}

func TestVerifyClaudeThinkingSignaturesConversationBinding(t *testing.T) {
	issueRequest := `{"model":"claude-sonnet-5-5","max_tokens":4096,"system":[{"type":"text","text":"You are helpful.","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":[{"type":"text","text":"` + thinkingSignatureFirstQuestion + `"}]}]}`
	signature := issueThinkingSignatureViaStream(t, issueRequest, "BindingSignature-", "unique-7f3a")

	tests := []struct {
		name          string
		firstQuestion string
		thinkingText  string
		bind          bool
		expected      string
	}{
		{name: "same prefix re-serialized without cache_control", firstQuestion: thinkingSignatureFirstQuestion, thinkingText: "先算组合数", bind: true},
		{name: "thinking text is ignored like the official API", firstQuestion: thinkingSignatureFirstQuestion, thinkingText: "完全不同的正文", bind: true},
		{name: "changed first question is bound to a different conversation", firstQuestion: "随便聊聊天气吧。", thinkingText: "先算组合数", bind: true, expected: "messages.1.content.0: Invalid `signature` in `thinking` block. The block is bound to a different conversation."},
		{name: "changed first question passes when binding is off", firstQuestion: "随便聊聊天气吧。", thinkingText: "先算组合数", bind: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block := map[string]any{"type": "thinking", "thinking": tt.thinkingText, "signature": signature}
			err := VerifyClaudeThinkingSignatures(thinkingReplayBody(t, tt.firstQuestion, block), tt.bind)
			if tt.expected == "" {
				assert.Nil(t, err)
				return
			}
			assert.Equal(t, tt.expected, claudeErrorMessage(t, err))
		})
	}
}

func TestClaudeThinkingSignatureRecorderRecordsNonStreamResponse(t *testing.T) {
	issueRequest := `{"model":"claude-sonnet-5-5","max_tokens":4096,"system":"You are helpful.","messages":[{"role":"user","content":"` + thinkingSignatureFirstQuestion + `"}]}`
	recorderCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	recorder := NewClaudeThinkingSignatureRecorder(recorderCtx.Writer, []byte(issueRequest))
	signature := "NonStreamSignature-c41d"
	_, err := recorder.Write([]byte(`{"id":"msg_2","type":"message","role":"assistant","content":[{"type":"thinking","thinking":"先算组合数","signature":"` + signature + `"},{"type":"text","text":"3/28"}]}`))
	require.NoError(t, err)

	block := map[string]any{"type": "thinking", "thinking": "先算组合数", "signature": signature}
	assert.Nil(t, VerifyClaudeThinkingSignatures(thinkingReplayBody(t, thinkingSignatureFirstQuestion, block), true))

	foreign := map[string]any{"type": "thinking", "thinking": "先算组合数", "signature": "SignatureIssuedByAnotherSite"}
	assert.Equal(t, "messages.1.content.0: Invalid `signature` in `thinking` block",
		claudeErrorMessage(t, VerifyClaudeThinkingSignatures(thinkingReplayBody(t, thinkingSignatureFirstQuestion, foreign), false)))
}
