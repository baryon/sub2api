package service

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"strings"

	"github.com/tidwall/gjson"
)

func ExtractContentModerationText(protocol string, body []byte) string {
	return ExtractContentModerationInput(protocol, body).Text
}

func ExtractContentModerationInput(protocol string, body []byte) ContentModerationInput {
	return extractContentModerationInput(protocol, body, true)
}

// Keyword checks share semantic moderation's current-user boundaries, but must
// inspect client-supplied reminder blocks as ordinary user text.
func extractContentModerationKeywordText(protocol string, body []byte) string {
	return extractContentModerationInput(protocol, body, false).Text
}

type moderationTextCollector struct {
	filterReminders bool
	keywordParts    *[]string
}

func extractContentModerationInput(protocol string, body []byte, filterReminders bool) ContentModerationInput {
	return extractContentModerationInputCore(protocol, body, filterReminders, true, nil)
}

// extractContentModerationInputFast 单次遍历请求体，同时产出语义审核输入（过滤 <system-reminder>）与本地关键词文本（保留 <system-reminder>）。
func extractContentModerationInputFast(protocol string, body []byte, includeKeywords, includeImages bool) (ContentModerationInput, string) {
	var kwParts []string
	var kwPtr *[]string
	if includeKeywords {
		kwPtr = &kwParts
	}
	content := extractContentModerationInputCore(protocol, body, true, includeImages, kwPtr)
	return content, normalizeContentModerationText(strings.Join(kwParts, "\n"))
}

func extractContentModerationInputCore(protocol string, body []byte, filterReminders, includeImages bool, keywordParts *[]string) ContentModerationInput {
	collector := moderationTextCollector{filterReminders: filterReminders, keywordParts: keywordParts}
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return ContentModerationInput{}
	}
	var parts []string
	var images []string
	var imagesPtr *[]string
	if includeImages {
		imagesPtr = &images
	}
	switch protocol {
	case ContentModerationProtocolAnthropicMessages:
		collector.collectLastAnthropicUserMessage(gjson.GetBytes(body, "messages"), &parts, imagesPtr)
	case ContentModerationProtocolOpenAIChat:
		collector.collectLastRoleMessage(gjson.GetBytes(body, "messages"), "user", &parts, imagesPtr)
	case ContentModerationProtocolOpenAIResponses:
		collector.collectLastResponsesInput(gjson.GetBytes(body, "input"), &parts, imagesPtr)
	case ContentModerationProtocolGemini:
		collector.collectLastGeminiContent(gjson.GetBytes(body, "contents"), &parts, imagesPtr)
	case ContentModerationProtocolOpenAIImages:
		collector.addModerationText(&parts, gjson.GetBytes(body, "prompt").String())
		collector.collectContentValue(gjson.GetBytes(body, "images"), &parts, imagesPtr)
	case ContentModerationProtocolTypeSafeSystemOne:
		// System One carries no client-harness reminder blocks, so a literal
		// <system-reminder> is ordinary user text and must never be skipped.
		moderationTextCollector{keywordParts: keywordParts}.collectSystemOneInput(body, &parts)
	default:
		collector.collectLastResponsesInput(gjson.GetBytes(body, "input"), &parts, imagesPtr)
		collector.collectLastRoleMessage(gjson.GetBytes(body, "messages"), "user", &parts, imagesPtr)
		collector.collectLastGeminiContent(gjson.GetBytes(body, "contents"), &parts, imagesPtr)
	}
	out := ContentModerationInput{
		Text:   normalizeContentModerationText(strings.Join(parts, "\n")),
		Images: normalizeModerationImages(images),
	}
	if filterReminders {
		out.Normalize()
	}
	return out
}

// collectSystemOneInput moderates every client-controlled text of a System One
// request: question IDs, every question field except the validated type,
// unknown top-level extension fields, and the evaluated state. Object keys are
// sent to Jev as part of the JSON, so they are moderated like values.
func (collector moderationTextCollector) collectSystemOneInput(body []byte, parts *[]string) {
	root := gjson.ParseBytes(body)
	questions := root.Get("questions")
	if !questions.IsObject() {
		collector.collectSystemOneText(questions, parts)
	}
	questions.ForEach(func(id, question gjson.Result) bool {
		collector.addModerationText(parts, id.String())
		if !question.IsObject() {
			collector.collectSystemOneText(question, parts)
			return true
		}
		question.ForEach(func(field, value gjson.Result) bool {
			switch field.String() {
			case "type":
				return true
			case "instructions", "criteria":
			default:
				collector.addModerationText(parts, field.String())
			}
			collector.collectSystemOneText(value, parts)
			return true
		})
		return true
	})
	root.ForEach(func(field, value gjson.Result) bool {
		switch field.String() {
		case "model", "stream", "state", "questions":
			return true
		}
		collector.addModerationText(parts, field.String())
		collector.collectSystemOneText(value, parts)
		return true
	})
	collector.collectSystemOneText(root.Get("state"), parts)
}

func (collector moderationTextCollector) collectSystemOneText(value gjson.Result, parts *[]string) {
	switch {
	case !value.Exists():
		return
	case value.Type == gjson.String:
		collector.addModerationText(parts, value.String())
	case value.IsArray():
		value.ForEach(func(_, child gjson.Result) bool {
			collector.collectSystemOneText(child, parts)
			return true
		})
	case value.IsObject():
		value.ForEach(func(key, child gjson.Result) bool {
			collector.addModerationText(parts, key.String())
			collector.collectSystemOneText(child, parts)
			return true
		})
	}
}

func lastJSONArrayElement(arr gjson.Result) (gjson.Result, bool) {
	var last gjson.Result
	var found bool
	arr.ForEach(func(_, item gjson.Result) bool {
		last = item
		found = true
		return true
	})
	return last, found
}

func (collector moderationTextCollector) collectLastRoleMessage(messages gjson.Result, role string, parts *[]string, images *[]string) {
	if !messages.IsArray() {
		return
	}
	last, ok := lastJSONArrayElement(messages)
	if !ok {
		return
	}
	if strings.ToLower(strings.TrimSpace(last.Get("role").String())) != role {
		return
	}
	var candidate []string
	var candidateKeywords []string
	var candidateImages []string
	sub := moderationTextCollector{filterReminders: collector.filterReminders}
	if collector.keywordParts != nil {
		sub.keywordParts = &candidateKeywords
	}
	var candidateImagesPtr *[]string
	if images != nil {
		candidateImagesPtr = &candidateImages
	}
	sub.collectContentValue(last.Get("content"), &candidate, candidateImagesPtr)
	hasText := normalizeContentModerationText(strings.Join(candidate, "\n")) != "" ||
		(len(candidateKeywords) > 0 && normalizeContentModerationText(strings.Join(candidateKeywords, "\n")) != "")
	if !hasText && len(candidateImages) == 0 {
		return
	}
	*parts = append(*parts, candidate...)
	if collector.keywordParts != nil && len(candidateKeywords) > 0 {
		*collector.keywordParts = append(*collector.keywordParts, candidateKeywords...)
	}
	if images != nil {
		*images = append(*images, candidateImages...)
	}
}

func (collector moderationTextCollector) collectLastAnthropicUserMessage(messages gjson.Result, parts *[]string, images *[]string) {
	if !messages.IsArray() {
		return
	}
	// Anthropic requests may append a system message after the user turn. It
	// does not represent a new model/tool turn, so retain the latest user
	// content while continuing to reject assistant/tool-ended loops.
	var lastNonSystem gjson.Result
	var lastRole string
	var found bool
	messages.ForEach(func(_, item gjson.Result) bool {
		r := strings.ToLower(strings.TrimSpace(item.Get("role").String()))
		if r == "system" {
			return true
		}
		lastNonSystem = item
		lastRole = r
		found = true
		return true
	})
	if !found || lastRole != "user" {
		return
	}
	var candidate []string
	var candidateKeywords []string
	var candidateImages []string
	sub := moderationTextCollector{filterReminders: collector.filterReminders}
	if collector.keywordParts != nil {
		sub.keywordParts = &candidateKeywords
	}
	var candidateImagesPtr *[]string
	if images != nil {
		candidateImagesPtr = &candidateImages
	}
	sub.collectAnthropicUserContentValue(lastNonSystem.Get("content"), &candidate, candidateImagesPtr)
	hasText := normalizeContentModerationText(strings.Join(candidate, "\n")) != "" ||
		(len(candidateKeywords) > 0 && normalizeContentModerationText(strings.Join(candidateKeywords, "\n")) != "")
	if !hasText && len(candidateImages) == 0 {
		return
	}
	*parts = append(*parts, candidate...)
	if collector.keywordParts != nil && len(candidateKeywords) > 0 {
		*collector.keywordParts = append(*collector.keywordParts, candidateKeywords...)
	}
	if images != nil {
		*images = append(*images, candidateImages...)
	}
}

func (collector moderationTextCollector) collectAnthropicUserContentValue(value gjson.Result, parts *[]string, images *[]string) {
	switch {
	case !value.Exists():
		return
	case value.Type == gjson.String:
		raw := value.String()
		if !collector.filterReminders || !isAnthropicSystemReminderText(raw) {
			collector.addModerationText(parts, raw)
		} else if collector.keywordParts != nil {
			collector.addKeywordOnlyText(raw)
		}
	case value.IsArray():
		value.ForEach(func(_, item gjson.Result) bool {
			collector.collectAnthropicUserContentValue(item, parts, images)
			return true
		})
	case value.IsObject():
		typ := strings.ToLower(strings.TrimSpace(value.Get("type").String()))
		switch typ {
		case "", "text", "input_text", "message":
			if value.Get("text").Exists() {
				raw := value.Get("text").String()
				if !collector.filterReminders || !isAnthropicSystemReminderText(raw) {
					collector.addModerationText(parts, raw)
				} else if collector.keywordParts != nil {
					collector.addKeywordOnlyText(raw)
				}
			}
			if value.Get("content").Exists() {
				collector.collectAnthropicUserContentValue(value.Get("content"), parts, images)
			}
		case "image_url", "input_image", "image":
			collector.collectContentValue(value, parts, images)
		}
	}
}

func isAnthropicSystemReminderText(text string) bool {
	return strings.HasPrefix(strings.TrimSpace(text), "<system-reminder>")
}

func (collector moderationTextCollector) collectLastResponsesInput(input gjson.Result, parts *[]string, images *[]string) {
	switch {
	case !input.Exists():
		return
	case input.Type == gjson.String:
		collector.addModerationText(parts, input.String())
	case input.IsArray():
		last, ok := lastJSONArrayElement(input)
		if !ok {
			return
		}
		if last.Get("type").String() == "compaction_trigger" {
			collector.collectResponsesBeforeCompaction(input.Array(), parts, images)
		} else {
			collector.collectSingleResponsesItem(last, parts, images)
		}
		if collector.filterReminders {
			input.ForEach(func(_, item gjson.Result) bool {
				collector.collectResponsesToolItem(item, parts, images)
				return true
			})
		}
	case input.IsObject():
		collector.collectSingleResponsesItem(input, parts, images)
		if collector.filterReminders {
			collector.collectResponsesToolItem(input, parts, images)
		}
	}
}

func (collector moderationTextCollector) collectResponsesBeforeCompaction(items []gjson.Result, parts *[]string, images *[]string) {
	previous := len(items) - 2
	if previous < 0 {
		return
	}
	if !collector.filterReminders {
		collector.collectSingleResponsesItem(items[previous], parts, images)
		return
	}
	// Keep keyword checks on the same turn as the standalone keyword collector.
	if collector.keywordParts != nil {
		var keywordText []string
		moderationTextCollector{}.collectSingleResponsesItem(items[previous], &keywordText, nil)
		*collector.keywordParts = append(*collector.keywordParts, keywordText...)
	}
	collector.keywordParts = nil
	if images == nil {
		var discarded []string
		images = &discarded
	}
	for i := previous; i >= 0; i-- {
		if collector.collectSingleResponsesItem(items[i], parts, images) {
			break
		}
	}
}

func (collector moderationTextCollector) collectResponsesToolItem(item gjson.Result, parts *[]string, images *[]string) {
	if isResponsesToolOutputType(item.Get("type").String()) {
		collector.keywordParts = nil
		collector.collectResponsesToolOutput(item.Get("output"), parts, images)
	}
}

func (collector moderationTextCollector) collectSingleResponsesItem(item gjson.Result, parts *[]string, images *[]string) bool {
	role := strings.ToLower(strings.TrimSpace(item.Get("role").String()))
	if role != "" && role != "user" {
		return false
	}
	var candidate []string
	var candidateKeywords []string
	var candidateImages []string
	sub := moderationTextCollector{filterReminders: collector.filterReminders}
	if collector.keywordParts != nil {
		sub.keywordParts = &candidateKeywords
	}
	var candidateImagesPtr *[]string
	if images != nil {
		candidateImagesPtr = &candidateImages
	}
	sub.collectContentValue(item.Get("content"), &candidate, candidateImagesPtr)
	if item.Get("type").String() == "input_text" || item.Get("text").Exists() {
		sub.collectContentValue(item, &candidate, candidateImagesPtr)
	}
	*parts = append(*parts, candidate...)
	if collector.keywordParts != nil && len(candidateKeywords) > 0 {
		*collector.keywordParts = append(*collector.keywordParts, candidateKeywords...)
	}
	if images != nil && len(candidateImages) > 0 {
		*images = append(*images, candidateImages...)
	}
	return normalizeContentModerationText(strings.Join(candidate, "\n")) != "" || len(candidateImages) > 0
}

func isResponsesToolOutputType(itemType string) bool {
	switch strings.ToLower(strings.TrimSpace(itemType)) {
	case "function_call_output", "custom_tool_call_output", "mcp_tool_call_output", "tool_search_output":
		return true
	default:
		return false
	}
}

func (collector moderationTextCollector) collectResponsesToolOutput(output gjson.Result, parts *[]string, images *[]string) {
	if images == nil {
		var discarded []string
		images = &discarded
	}
	partsBefore := len(*parts)
	imagesBefore := len(*images)
	seen := make(map[string]struct{})
	collector.collectResponsesToolOutputValue(output, parts, images, seen)
	if len(*parts) != partsBefore || len(*images) != imagesBefore || !output.Exists() {
		return
	}
	if raw := strings.TrimSpace(output.Raw); raw != "" && raw != "null" {
		collector.addModerationText(parts, raw)
	}
}

// collectResponsesToolOutputValue walks every textual leaf in an arbitrary
// structured tool result. Unlike message content, tool output has no fixed
// schema: recognized text/content fields do not make sibling fields safe to
// ignore because the complete object is forwarded back to the model.
func (collector moderationTextCollector) collectResponsesToolOutputValue(value gjson.Result, parts *[]string, images *[]string, seen map[string]struct{}) {
	switch {
	case !value.Exists():
		return
	case value.Type == gjson.String:
		text := strings.TrimSpace(value.String())
		if text == "" || isToolOutputMediaDataURI(text) {
			return
		}
		if _, duplicate := seen[text]; duplicate {
			return
		}
		partsBefore := len(*parts)
		collector.addModerationText(parts, text)
		if len(*parts) != partsBefore {
			seen[text] = struct{}{}
		}
	case value.IsArray():
		value.ForEach(func(_, item gjson.Result) bool {
			collector.collectResponsesToolOutputValue(item, parts, images, seen)
			return true
		})
	case value.IsObject():
		collectContentObjectImages(value, images)
		value.ForEach(func(key, child gjson.Result) bool {
			if key.String() == "type" && isToolOutputContentDiscriminator(child.String()) {
				return true
			}
			collector.collectResponsesToolOutputValue(child, parts, images, seen)
			return true
		})
	}
}

func isToolOutputContentDiscriminator(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "text", "input_text", "output_text", "message", "image_url", "input_image", "image":
		return true
	default:
		return false
	}
}

func isToolOutputMediaDataURI(value string) bool {
	trimmed := strings.TrimSpace(value)
	lower := strings.ToLower(trimmed)
	return strings.HasPrefix(lower, "data:image/") || strings.HasPrefix(lower, "data:video/")
}

func (collector moderationTextCollector) collectLastGeminiContent(contents gjson.Result, parts *[]string, images *[]string) {
	if !contents.IsArray() {
		return
	}
	last, ok := lastJSONArrayElement(contents)
	if !ok {
		return
	}
	role := strings.ToLower(strings.TrimSpace(last.Get("role").String()))
	if role != "" && role != "user" {
		return
	}
	var candidate []string
	var candidateKeywords []string
	var candidateImages []string
	sub := moderationTextCollector{filterReminders: collector.filterReminders}
	if collector.keywordParts != nil {
		sub.keywordParts = &candidateKeywords
	}
	var candidateImagesPtr *[]string
	if images != nil {
		candidateImagesPtr = &candidateImages
	}
	if arr := last.Get("parts"); arr.IsArray() {
		arr.ForEach(func(_, part gjson.Result) bool {
			sub.addModerationText(&candidate, part.Get("text").String())
			if candidateImagesPtr != nil {
				addGeminiModerationImage(candidateImagesPtr, part)
			}
			return true
		})
	}
	hasText := normalizeContentModerationText(strings.Join(candidate, "\n")) != "" ||
		(len(candidateKeywords) > 0 && normalizeContentModerationText(strings.Join(candidateKeywords, "\n")) != "")
	if !hasText && len(candidateImages) == 0 {
		return
	}
	*parts = append(*parts, candidate...)
	if collector.keywordParts != nil && len(candidateKeywords) > 0 {
		*collector.keywordParts = append(*collector.keywordParts, candidateKeywords...)
	}
	if images != nil {
		*images = append(*images, candidateImages...)
	}
}

func (collector moderationTextCollector) collectContentValue(value gjson.Result, parts *[]string, images *[]string) {
	switch {
	case !value.Exists():
		return
	case value.Type == gjson.String:
		collector.addModerationText(parts, value.String())
	case value.IsArray():
		value.ForEach(func(_, item gjson.Result) bool {
			collector.collectContentValue(item, parts, images)
			return true
		})
	case value.IsObject():
		typ := strings.ToLower(strings.TrimSpace(value.Get("type").String()))
		collectContentObjectImages(value, images)
		switch typ {
		case "", "text", "input_text", "message":
			if value.Get("text").Exists() {
				collector.addModerationText(parts, value.Get("text").String())
			}
			if value.Get("content").Exists() {
				collector.collectContentValue(value.Get("content"), parts, images)
			}
		case "image_url", "input_image", "image":
		}
	}
}

func collectContentObjectImages(value gjson.Result, images *[]string) {
	if images == nil {
		return
	}
	addModerationImage(images, value.Get("image_url.url").String())
	addModerationImage(images, value.Get("image_url").String())
	addModerationImage(images, value.Get("url").String())
	addModerationImage(images, value.Get("source.url").String())
	addModerationImageData(images, value.Get("source.media_type").String(), value.Get("source.data").String())
	addModerationImageData(images, value.Get("source.mediaType").String(), value.Get("source.data").String())
	addModerationImageData(images, value.Get("media_type").String(), value.Get("data").String())
	addModerationImageData(images, value.Get("mime_type").String(), value.Get("data").String())
	addModerationImageData(images, value.Get("mimeType").String(), value.Get("data").String())
	addModerationImage(images, value.Get("source.data").String())
	addModerationImage(images, value.Get("data").String())
	addModerationImage(images, value.Get("base64").String())
}

func addGeminiModerationImage(images *[]string, part gjson.Result) {
	if inlineData := part.Get("inline_data"); inlineData.IsObject() {
		mimeType := strings.TrimSpace(inlineData.Get("mime_type").String())
		data := strings.TrimSpace(inlineData.Get("data").String())
		if mimeType != "" && data != "" {
			addModerationImage(images, fmt.Sprintf("data:%s;base64,%s", mimeType, data))
		}
	}
	if inlineData := part.Get("inlineData"); inlineData.IsObject() {
		mimeType := strings.TrimSpace(inlineData.Get("mimeType").String())
		data := strings.TrimSpace(inlineData.Get("data").String())
		if mimeType != "" && data != "" {
			addModerationImage(images, fmt.Sprintf("data:%s;base64,%s", mimeType, data))
		}
	}
	addModerationImage(images, part.Get("file_data.file_uri").String())
	addModerationImage(images, part.Get("fileData.fileUri").String())
}

func addModerationImageData(images *[]string, mimeType string, data string) {
	mimeType = strings.TrimSpace(mimeType)
	data = strings.TrimSpace(data)
	if mimeType == "" || data == "" {
		return
	}
	addModerationImage(images, fmt.Sprintf("data:%s;base64,%s", mimeType, data))
}

func addModerationImage(images *[]string, image string) {
	image = strings.TrimSpace(image)
	if image == "" {
		return
	}
	if strings.HasPrefix(image, "data:") || strings.HasPrefix(image, "http://") || strings.HasPrefix(image, "https://") {
		*images = append(*images, image)
	}
}

func normalizeModerationImages(images []string) []string {
	out := make([]string, 0, len(images))
	seen := make(map[string]struct{}, len(images))
	for _, image := range images {
		image = strings.TrimSpace(image)
		if image == "" {
			continue
		}
		if _, ok := seen[image]; ok {
			continue
		}
		seen[image] = struct{}{}
		out = append(out, image)
	}
	return out
}

func limitContentModerationImages(images []string) []string {
	if len(images) <= maxContentModerationInputImages {
		return images
	}
	idx, err := rand.Int(rand.Reader, big.NewInt(int64(len(images))))
	if err != nil {
		return images[:maxContentModerationInputImages]
	}
	return []string{images[int(idx.Int64())]}
}

func (collector moderationTextCollector) addKeywordOnlyText(text string) {
	if collector.keywordParts == nil {
		return
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	*collector.keywordParts = append(*collector.keywordParts, text)
}

func (collector moderationTextCollector) addModerationText(parts *[]string, text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if collector.keywordParts != nil {
		*collector.keywordParts = append(*collector.keywordParts, text)
	}
	if collector.filterReminders && strings.Contains(text, "<system-reminder>") {
		return
	}
	*parts = append(*parts, text)
}

func normalizeContentModerationText(text string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(text)), " ")
}
