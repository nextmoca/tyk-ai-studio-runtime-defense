package openai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

const OmissionMarker = "[Next Moca omitted nonessential context for this request.]"

type Record struct {
	ID         string
	Kind       string
	Source     string
	SourceKind string
	Text       string
}

// Support classifies how much of a request body the adapter can govern.
type Support string

const (
	// Supported means every message is understood and candidate context can
	// be selected and rewritten.
	Supported Support = "supported"
	// NotChat means the body carries no usable messages array, so it is not a
	// chat request this adapter applies to.
	NotChat Support = "not_chat"
	// ContentParts means a message's content is not a string, null, or an
	// array of content parts, or a content part is not an object of a known
	// type, or a text part has no string text. The adapter cannot tell what
	// the provider will read from such a message.
	ContentParts Support = "content_parts"
	// InvalidMessage means a message is not an object with a string role.
	InvalidMessage Support = "invalid_message"
	// NoTask means there is no non-empty user message to use as the task.
	NoTask Support = "no_task_message"
	// DuplicateKeys means the request root or a message repeats a JSON key.
	// Parsers disagree on which value wins, so the adapter cannot know which
	// content the provider will read.
	DuplicateKeys Support = "duplicate_keys"
)

type Request struct {
	root         map[string]json.RawMessage
	messages     []message
	candidates   []candidate
	taskIndex    int
	functionRole bool
	// instructions are system and developer text and tool descriptions. They
	// are sent whole as kind "instruction" and rewritten only from the
	// service's instructions[] block, never trimmed.
	instructions []instruction
}

// instruction is one instruction text field: path addresses it from the body
// root and source names it as a 0-based JSON field path.
type instruction struct {
	id         string
	sourceKind string
	source     string
	path       []any
	text       string
}

type message struct {
	fields map[string]json.RawMessage
	role   string
	// content is the message's string content. It is empty when the content
	// is missing, null, or an array of parts.
	content string
	// parts holds the content-part array, when content is one.
	parts []contentPart
}

// contentPart is one element of an OpenAI content-part array. Only parts of
// type "text" carry text the adapter reads; every other part is kept as its
// original JSON.
type contentPart struct {
	raw    json.RawMessage
	fields map[string]json.RawMessage
	isText bool
	text   string
}

// candidate is one record sent for selection: the string content of a
// message, or the text of one text part of a message.
type candidate struct {
	id           string
	messageIndex int
	// partIndex is the position of the text part in the content array, or
	// -1 when the record is the message's string content.
	partIndex int
	text      string
}

// Parse inspects an OpenAI-compatible request body. The returned Support says
// whether the adapter can govern it; the Request is usable only when Support is
// Supported. An error means the body is not valid JSON.
func Parse(raw []byte) (Request, Support, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return Request{}, NotChat, fmt.Errorf("decode OpenAI-compatible request: %w", err)
	}
	rootKeys, rootDuplicate, err := scanObjectKeys(raw)
	if err != nil {
		return Request{}, NotChat, fmt.Errorf("decode OpenAI-compatible request: %w", err)
	}
	if _, hasMessages := rootKeys["messages"]; !hasMessages {
		return Request{}, NotChat, nil
	}
	if rootDuplicate {
		// Checked before the retained value of "messages" is inspected: a
		// parser that keeps the first of two "messages" keys sees a different
		// request from the one Go decoded.
		return Request{}, DuplicateKeys, nil
	}
	var rawMessages []json.RawMessage
	if err := json.Unmarshal(root["messages"], &rawMessages); err != nil {
		return Request{}, NotChat, nil
	}
	if len(rawMessages) == 0 {
		return Request{}, NotChat, nil
	}

	request := Request{root: root, taskIndex: -1}
	for _, rawMessage := range rawMessages {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(rawMessage, &fields); err != nil {
			return Request{}, InvalidMessage, nil
		}
		if _, duplicate, err := scanObjectKeys(rawMessage); err != nil || duplicate {
			return Request{}, DuplicateKeys, nil
		}
		role, ok := stringField(fields, "role")
		if !ok || role == "" {
			return Request{}, InvalidMessage, nil
		}
		content, parts, support := parseContent(fields)
		if support != Supported {
			return Request{}, support, nil
		}
		if role == "function" {
			// Legacy function-role results are never selected or rewritten.
			request.functionRole = true
		}
		request.messages = append(request.messages, message{
			fields:  fields,
			role:    role,
			content: content,
			parts:   parts,
		})
	}

	for index := len(request.messages) - 1; index >= 0; index-- {
		if request.messages[index].role == "user" && strings.TrimSpace(request.messages[index].text()) != "" {
			request.taskIndex = index
			break
		}
	}
	if request.taskIndex < 0 {
		return Request{}, NoTask, nil
	}

	for index, message := range request.messages {
		if !isCandidate(message.role, index, request.taskIndex) {
			continue
		}
		if message.parts == nil {
			if strings.TrimSpace(message.content) != "" {
				request.candidates = append(request.candidates, candidate{
					id:           recordID(index),
					messageIndex: index,
					partIndex:    -1,
					text:         message.content,
				})
			}
			continue
		}
		for partIndex, part := range message.parts {
			if !part.isText || strings.TrimSpace(part.text) == "" {
				continue
			}
			request.candidates = append(request.candidates, candidate{
				id:           partRecordID(index, partIndex),
				messageIndex: index,
				partIndex:    partIndex,
				text:         part.text,
			})
		}
	}
	request.addInstructions()
	return request, Supported, nil
}

// addInstructions registers system and developer message text and every
// string "description" under the request's tools.
func (r *Request) addInstructions() {
	for index, message := range r.messages {
		if message.role != "system" && message.role != "developer" {
			continue
		}
		if message.parts == nil {
			r.addInstruction(message.role, []any{"messages", index, "content"}, message.content)
			continue
		}
		for partIndex, part := range message.parts {
			if part.isText {
				r.addInstruction(message.role, []any{"messages", index, "content", partIndex, "text"}, part.text)
			}
		}
	}
	rawTools, ok := r.root["tools"]
	if !ok {
		return
	}
	tools, err := decodeAny(rawTools)
	if err != nil {
		return
	}
	var walk func(path []any, node any)
	walk = func(path []any, node any) {
		switch typed := node.(type) {
		case map[string]any:
			keys := make([]string, 0, len(typed))
			for key := range typed {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				childPath := append(append([]any{}, path...), key)
				if text, ok := typed[key].(string); ok && key == "description" {
					r.addInstruction("tool", childPath, text)
					continue
				}
				walk(childPath, typed[key])
			}
		case []any:
			for index, child := range typed {
				walk(append(append([]any{}, path...), index), child)
			}
		}
	}
	walk([]any{"tools"}, tools)
}

func (r *Request) addInstruction(sourceKind string, path []any, text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	var source strings.Builder
	source.WriteString("openai_chat")
	for _, part := range path {
		if index, ok := part.(int); ok {
			fmt.Fprintf(&source, "[%d]", index)
		} else {
			fmt.Fprintf(&source, ".%v", part)
		}
	}
	r.instructions = append(r.instructions, instruction{
		id: fmt.Sprintf("instruction-%d", len(r.instructions)), sourceKind: sourceKind,
		source: source.String(), path: path, text: text,
	})
}

// InstructionCount returns the number of instruction records sent for screening.
func (r Request) InstructionCount() int { return len(r.instructions) }

// RewriteInstructions writes each returned instruction text into the field it
// was read from, on top of body. A missing entry, or the same text, leaves the
// field unchanged; changed reports whether anything was written.
func (r Request) RewriteInstructions(body []byte, texts map[string]string) (rewritten []byte, changed bool, err error) {
	if len(r.instructions) == 0 || len(texts) == 0 {
		return body, false, nil
	}
	root, err := decodeAny(body)
	if err != nil {
		return nil, false, err
	}
	for _, instruction := range r.instructions {
		text, ok := texts[instruction.id]
		if !ok || text == instruction.text {
			continue
		}
		if err := setInstructionPath(root, instruction.path, text); err != nil {
			return nil, false, fmt.Errorf("rewrite %s: %w", instruction.source, err)
		}
		changed = true
	}
	if !changed {
		return body, false, nil
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(root); err != nil {
		return nil, false, err
	}
	return bytes.TrimRight(out.Bytes(), "\n"), true, nil
}

// decodeAny decodes JSON keeping numbers as written.
func decodeAny(raw []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

// setPath writes value at path inside root; every step must already exist.
func setInstructionPath(root any, path []any, value string) error {
	node := root
	for i, part := range path {
		last := i == len(path)-1
		switch key := part.(type) {
		case string:
			object, ok := node.(map[string]any)
			if !ok {
				return fmt.Errorf("path step %v is not an object", part)
			}
			if last {
				object[key] = value
				return nil
			}
			node = object[key]
		case int:
			array, ok := node.([]any)
			if !ok || key < 0 || key >= len(array) {
				return fmt.Errorf("path step %v is not an array index", part)
			}
			if last {
				array[key] = value
				return nil
			}
			node = array[key]
		}
	}
	return fmt.Errorf("empty path")
}

// parseContent reads a message's content. String content is returned as is.
// Missing or null content has no text. An array is read as OpenAI content
// parts: each element must be an object whose type is "text" (with string
// text) or one of nonTextPartTypes, which are kept unchanged. Any other
// content value or part is not supported.
func parseContent(fields map[string]json.RawMessage) (string, []contentPart, Support) {
	raw, ok := fields["content"]
	if !ok {
		return "", nil, Supported
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", nil, ContentParts
	}
	switch trimmed[0] {
	case 'n':
		if string(trimmed) == "null" {
			return "", nil, Supported
		}
		return "", nil, ContentParts
	case '"':
		var content string
		if err := json.Unmarshal(trimmed, &content); err != nil {
			return "", nil, ContentParts
		}
		return content, nil, Supported
	case '[':
		var rawParts []json.RawMessage
		if err := json.Unmarshal(trimmed, &rawParts); err != nil {
			return "", nil, ContentParts
		}
		parts := make([]contentPart, 0, len(rawParts))
		for _, rawPart := range rawParts {
			part, support := parseContentPart(rawPart)
			if support != Supported {
				return "", nil, support
			}
			parts = append(parts, part)
		}
		return "", parts, Supported
	default:
		return "", nil, ContentParts
	}
}

// nonTextPartTypes are the OpenAI chat content-part types that carry no text
// the adapter sends for selection. They are kept unchanged.
var nonTextPartTypes = map[string]struct{}{
	"image_url":   {},
	"input_audio": {},
	"file":        {},
	"refusal":     {},
}

func parseContentPart(raw json.RawMessage) (contentPart, Support) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return contentPart{}, ContentParts
	}
	if _, duplicate, err := scanObjectKeys(raw); err != nil || duplicate {
		return contentPart{}, DuplicateKeys
	}
	partType, ok := stringField(fields, "type")
	if !ok {
		return contentPart{}, ContentParts
	}
	part := contentPart{raw: raw, fields: fields}
	if _, skipped := nonTextPartTypes[partType]; skipped {
		return part, Supported
	}
	if partType != "text" {
		// A part type the adapter does not know may carry text the provider
		// reads, so the request is not governed rather than half-read.
		return contentPart{}, ContentParts
	}
	text, ok := stringField(fields, "text")
	if !ok {
		return contentPart{}, ContentParts
	}
	part.isText = true
	part.text = text
	return part, Supported
}

// text is the user-authored text of a message: its string content, or the
// text of its text parts joined with a newline.
func (m message) text() string {
	if m.parts == nil {
		return m.content
	}
	texts := make([]string, 0, len(m.parts))
	for _, part := range m.parts {
		if part.isText {
			texts = append(texts, part.text)
		}
	}
	return strings.Join(texts, "\n")
}

// HasFunctionRole reports whether the request carries a legacy function-role
// message. Those messages are left unchanged and never sent for selection.
func (r Request) HasFunctionRole() bool {
	return r.functionRole
}

// scanObjectKeys returns the keys of the top-level JSON object in raw and
// whether any key repeats. Keys are compared after unescaping, as a parser
// would see them. A value that is not an object has no keys.
func scanObjectKeys(raw []byte) (map[string]struct{}, bool, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil {
		return nil, false, err
	}
	if delimiter, ok := token.(json.Delim); !ok || delimiter != '{' {
		return nil, false, nil
	}
	seen := make(map[string]struct{})
	duplicate := false
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return nil, false, err
		}
		key, ok := keyToken.(string)
		if !ok {
			return nil, false, fmt.Errorf("object key is not a string")
		}
		if _, repeated := seen[key]; repeated {
			duplicate = true
		}
		seen[key] = struct{}{}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, false, err
		}
	}
	return seen, duplicate, nil
}

func (r Request) Records() []Record {
	records := make([]Record, 0, len(r.candidates)+len(r.instructions))
	for _, candidate := range r.candidates {
		role := r.messages[candidate.messageIndex].role
		records = append(records, Record{
			ID:         candidate.id,
			Kind:       recordKind(role),
			Source:     "tyk-ai-studio",
			SourceKind: sourceKind(role),
			Text:       candidate.text,
		})
	}
	for _, instruction := range r.instructions {
		records = append(records, Record{
			ID: instruction.id, Kind: "instruction", Source: instruction.source,
			SourceKind: instruction.sourceKind, Text: instruction.text,
		})
	}
	return records
}

func (r Request) TaskPrompt() string {
	if r.taskIndex < 0 || r.taskIndex >= len(r.messages) {
		return ""
	}
	return r.messages[r.taskIndex].text()
}

func (r Request) CandidateCount() int {
	return len(r.candidates)
}

func (r Request) HasCandidate(id string) bool {
	_, _, ok := r.candidateForSelection(id)
	return ok
}

// IsLiteralCandidate reports whether excerpt occurs verbatim in the source
// candidate record addressed by id. Child IDs emitted by the hosted
// autochunker are mapped to their parent record before this check.
func (r Request) IsLiteralCandidate(id, excerpt string) bool {
	position, _, ok := r.candidateForSelection(id)
	if !ok || strings.TrimSpace(excerpt) == "" {
		return false
	}
	return strings.Contains(r.candidates[position].text, excerpt)
}

// RewriteSelected writes each candidate record's replacement into the field
// the record came from: the message's string content, or the text of that
// content part. A candidate with selected excerpts receives them in chunk
// order; any other candidate receives the omission marker. No other field,
// part, or message is changed.
func (r Request) RewriteSelected(excerpts map[string]string) ([]byte, error) {
	if len(excerpts) == 0 {
		return nil, fmt.Errorf("at least one selected record excerpt is required")
	}
	grouped := make(map[int][]selectedExcerpt, len(excerpts))
	for id, excerpt := range excerpts {
		position, chunkIndex, ok := r.candidateForSelection(id)
		if !ok || strings.TrimSpace(excerpt) == "" {
			continue
		}
		grouped[position] = append(grouped[position], selectedExcerpt{
			partIndex: chunkIndex,
			text:      excerpt,
		})
	}
	if len(grouped) == 0 {
		return nil, fmt.Errorf("no selected excerpts match candidate messages")
	}
	for position := range grouped {
		sort.SliceStable(grouped[position], func(left, right int) bool {
			return grouped[position][left].partIndex < grouped[position][right].partIndex
		})
	}

	// replacements[messageIndex][partIndex] is the new text for one
	// candidate; partIndex -1 is the message's string content.
	replacements := make(map[int]map[int]string, len(r.candidates))
	for position, candidate := range r.candidates {
		content := OmissionMarker
		if parts, selected := grouped[position]; selected {
			content = joinSelectedExcerpts(parts)
		}
		if replacements[candidate.messageIndex] == nil {
			replacements[candidate.messageIndex] = make(map[int]string)
		}
		replacements[candidate.messageIndex][candidate.partIndex] = content
	}

	rewrittenMessages := make([]json.RawMessage, 0, len(r.messages))
	for index, message := range r.messages {
		fields := copyFields(message.fields)
		if replaced, ok := replacements[index]; ok {
			content, err := rewriteContent(message, replaced)
			if err != nil {
				return nil, fmt.Errorf("encode message %d content: %w", index, err)
			}
			fields["content"] = content
		}
		encoded, err := json.Marshal(fields)
		if err != nil {
			return nil, fmt.Errorf("encode message %d: %w", index, err)
		}
		rewrittenMessages = append(rewrittenMessages, encoded)
	}

	encodedMessages, err := json.Marshal(rewrittenMessages)
	if err != nil {
		return nil, fmt.Errorf("encode messages: %w", err)
	}
	root := copyFields(r.root)
	root["messages"] = encodedMessages
	encodedRoot, err := json.Marshal(root)
	if err != nil {
		return nil, fmt.Errorf("encode rewritten request: %w", err)
	}
	return encodedRoot, nil
}

// rewriteContent encodes a message's content with replacement text. For string
// content the replacement keyed -1 becomes the new string. For a content-part
// array only the "text" field of each replaced part changes; every other part
// keeps its original JSON.
func rewriteContent(message message, replaced map[int]string) (json.RawMessage, error) {
	if message.parts == nil {
		return json.Marshal(replaced[-1])
	}
	parts := make([]json.RawMessage, 0, len(message.parts))
	for partIndex, part := range message.parts {
		text, ok := replaced[partIndex]
		if !ok {
			parts = append(parts, part.raw)
			continue
		}
		encodedText, err := json.Marshal(text)
		if err != nil {
			return nil, err
		}
		fields := copyFields(part.fields)
		fields["text"] = encodedText
		encodedPart, err := json.Marshal(fields)
		if err != nil {
			return nil, err
		}
		parts = append(parts, encodedPart)
	}
	return json.Marshal(parts)
}

type selectedExcerpt struct {
	partIndex int
	text      string
}

func joinSelectedExcerpts(parts []selectedExcerpt) string {
	content := make([]string, 0, len(parts))
	for _, part := range parts {
		content = append(content, part.text)
	}
	return strings.Join(content, "\n\n")
}

// candidateForSelection resolves an internal delivery ID to the position of
// the candidate record it belongs to and its one-based chunk index (0 for an
// unsplit record). The hosted Select API retains the original record ID and
// returns a separate one-based chunk_index; the thin client combines those
// fields into "<original-id>#<one-based-part>" only for delivery. Record IDs
// never contain "#", so the split is unambiguous. Unknown or malformed IDs are
// rejected.
func (r Request) candidateForSelection(id string) (int, int, bool) {
	for position, candidate := range r.candidates {
		if id == candidate.id {
			return position, 0, true
		}
		part, found := strings.CutPrefix(id, candidate.id+"#")
		if !found {
			continue
		}
		chunkIndex, err := strconv.Atoi(part)
		if err == nil && chunkIndex > 0 {
			return position, chunkIndex, true
		}
	}
	return 0, 0, false
}

func (r Request) RewriteSingleCandidate(rendered string) ([]byte, error) {
	if r.CandidateCount() != 1 {
		return nil, fmt.Errorf("single-candidate rewrite requires exactly one candidate record")
	}
	return r.RewriteSelected(map[string]string{r.candidates[0].id: rendered})
}

func isCandidate(role string, index, taskIndex int) bool {
	switch role {
	case "tool", "assistant":
		return true
	case "user":
		return index != taskIndex
	default:
		return false
	}
}

func recordKind(role string) string {
	switch role {
	case "tool":
		return "tool_result"
	case "assistant":
		return "llm_response"
	default:
		return "user_input"
	}
}

func sourceKind(role string) string {
	switch role {
	case "tool":
		return "tool"
	case "assistant":
		// The hosted API's source_kind enum has no class for model-authored
		// text, so assistant messages are sent as "unknown".
		return "unknown"
	default:
		return "user"
	}
}

// recordID is the record ID for a message's string content.
func recordID(index int) string {
	return fmt.Sprintf("tyk:%d", index)
}

// partRecordID is the record ID for one text part of a message's content
// array; partIndex is the part's position in that array.
func partRecordID(index, partIndex int) string {
	return fmt.Sprintf("tyk:%d.p%d", index, partIndex)
}

func stringField(fields map[string]json.RawMessage, key string) (string, bool) {
	raw, ok := fields[key]
	if !ok {
		return "", false
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	return value, true
}

func copyFields(fields map[string]json.RawMessage) map[string]json.RawMessage {
	copy := make(map[string]json.RawMessage, len(fields))
	for key, value := range fields {
		copy[key] = append(json.RawMessage(nil), value...)
	}
	return copy
}
