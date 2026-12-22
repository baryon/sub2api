package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func runDeepSeekAnthropicPassthroughWire(wire string) (*httptest.ResponseRecorder, *streamingResult, error) {
	recorder, _, result, err := runDeepSeekAnthropicPassthroughBody(io.NopCloser(strings.NewReader(wire)), &config.Config{})
	return recorder, result, err
}

func runDeepSeekAnthropicPassthroughBody(body io.ReadCloser, cfg *config.Config) (*httptest.ResponseRecorder, *gin.Context, *streamingResult, error) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Deepseek-Request-Id": []string{"ds-req-1"}},
		Body:       body,
	}
	result, err := (&GatewayService{cfg: cfg}).handleStreamingResponseAnthropicAPIKeyPassthrough(
		context.Background(), resp, c, deepSeekSSEGuardTestAccount(), time.Now(), "deepseek-chat",
	)
	return recorder, c, result, err
}

func TestDeepSeekAnthropicPassthroughInBandErrorBeforeOutputFailsOverRedacted(t *testing.T) {
	for _, eol := range []string{"\n", "\r\n"} {
		wire := strings.Join([]string{
			"event: ping", `data: {"type":"ping"}`, "",
			"event: error",
			`data: {"type":"error","error":{"type":"overloaded_error","message":"busy ` + deepSeekSSEGuardTestAPIKey + `"}}`,
			"", "",
		}, eol)
		recorder, _, err := runDeepSeekAnthropicPassthroughWire(wire)

		var failoverErr *UpstreamFailoverError
		require.ErrorAs(t, err, &failoverErr)
		require.Equal(t, 529, failoverErr.StatusCode)
		require.NotContains(t, string(failoverErr.ResponseBody), deepSeekSSEGuardTestAPIKey)
		require.Empty(t, recorder.Body.String())
	}
}

func TestDeepSeekAnthropicPassthroughInBandErrorAfterOutputIsForwardedRedacted(t *testing.T) {
	wire := "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n" +
		"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"busy " + deepSeekSSEGuardTestAPIKey + "\"}}\n\n"
	recorder, _, err := runDeepSeekAnthropicPassthroughWire(wire)

	require.Error(t, err)
	var failoverErr *UpstreamFailoverError
	require.NotErrorAs(t, err, &failoverErr)
	require.Contains(t, recorder.Body.String(), "hello")
	require.Contains(t, recorder.Body.String(), "event: error")
	require.NotContains(t, recorder.Body.String(), deepSeekSSEGuardTestAPIKey)
}

func TestDeepSeekAnthropicPassthroughPreservesCRLFAndStopsAtTerminal(t *testing.T) {
	wire := "event: message_start\r\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":7}}}\r\n\r\n" +
		"event: message_stop\r\ndata: {\"type\":\"message_stop\"}\r\n\r\n"
	recorder, result, err := runDeepSeekAnthropicPassthroughWire(wire + "data: ignored\r\n\r\n")

	require.NoError(t, err)
	require.Equal(t, 7, result.usage.InputTokens)
	require.Equal(t, wire, recorder.Body.String())
	require.Equal(t, "ds-req-1", recorder.Header().Get("X-Deepseek-Request-Id"))
}

func TestDeepSeekAnthropicPassthroughKeepsClientAliveBeforeFirstContent(t *testing.T) {
	const terminal = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	reader, writer := io.Pipe()
	go func() {
		for i := 0; i < 7; i++ {
			_, _ = io.WriteString(writer, ": keep-alive\n\n")
			time.Sleep(200 * time.Millisecond)
		}
		_, _ = io.WriteString(writer, terminal)
		_ = writer.Close()
	}()
	cfg := &config.Config{}
	cfg.Gateway.StreamKeepaliveInterval = 1
	recorder, _, _, err := runDeepSeekAnthropicPassthroughBody(reader, cfg)

	require.NoError(t, err)
	body := recorder.Body.String()
	require.True(t, strings.HasPrefix(body, "event: ping\n"), body)
	require.Equal(t, 1, strings.Count(body, "event: ping"), "提交后由上游自身的保活负责")
	require.True(t, strings.HasSuffix(body, terminal), body)
}

func TestDeepSeekAnthropicPassthroughHeldErrorIsNotMarkedCommitted(t *testing.T) {
	const start = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{}}\n\n"
	const errEvent = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"busy\"}}"
	for _, tc := range []struct {
		name, text, tail string
		delivered        bool
	}{
		{name: "held", text: "answers", tail: "\n\n"},
		{name: "delivered", text: "hello", tail: "\n\n", delivered: true},
		{name: "delivered without boundary", text: "hello", tail: "\n", delivered: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := start + deepSeekSSEGuardDeltaEvent(t, deepSeekSSESensitiveProtocolAnthropic, tc.text, 0, "m") + errEvent + tc.tail
			recorder, c, _, err := runDeepSeekAnthropicPassthroughBody(io.NopCloser(strings.NewReader(wire)), &config.Config{})
			require.Error(t, err)
			require.Equal(t, tc.delivered, strings.Contains(recorder.Body.String(), "event: error"))
			require.Equal(t, tc.delivered, IsResponseCommitted(c))
		})
	}
}
