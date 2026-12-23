package service

import (
	"errors"
	"strings"

	"github.com/tidwall/gjson"
)

var errOpenAIEmptyResponseRetry = errors.New("retry empty OpenAI response on the same account")

// A server_error with this exact message is a failed attempt. Do not infer
// emptiness from missing usage: streamed text and tool calls may precede it.
func isOpenAIEmptyResponseFailure(payload []byte, message string) bool {
	if strings.TrimSpace(message) != "Empty response received. Please retry." || !gjson.ValidBytes(payload) {
		return false
	}
	code := gjson.GetBytes(payload, "response.error.code").String()
	if code == "" {
		code = gjson.GetBytes(payload, "error.code").String()
	}
	return code == "server_error"
}

// Some Astra streams send empty item boundaries or private reasoning before
// failing. Keep just these in the existing bounded stage. Tool calls (even
// without arguments), visible summaries and unknown item types commit normally.
func openAIEmptyResponsePrelude(data []byte, event string) bool {
	switch event {
	case "response.output_item.added", "response.output_item.done":
		if !gjson.ValidBytes(data) {
			return false
		}
		item := gjson.GetBytes(data, "item")
		switch item.Get("type").String() {
		case "reasoning":
			// Encrypted reasoning is private. Any summary, refusal or
			// non-empty content stops the replay window.
			if openAIStreamItemHasVisibleOutput(item) || len(item.Get("content").Array()) != 0 {
				return false
			}
			for _, part := range item.Get("summary").Array() {
				if part.Get("type").String() != "summary_text" || part.Get("text").String() != "" {
					return false
				}
			}
			return true
		case "message":
			return !openAIStreamItemHasVisibleOutput(item) && !openAIStreamAddedEventStartsClientOutput(data, "response.output_item.added")
		}
	}
	return false
}
