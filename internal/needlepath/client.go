package needlepath

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/nextmoca/tyk-ai-studio-runtime-defense/internal/config"
)

const (
	selectPath       = "/v1/context/select"
	maxRequestBytes  = 6 * 1024 * 1024
	maxResponseBytes = 6 * 1024 * 1024

	OutcomeEngaged           = "engaged"
	OutcomeSelected          = "selected"
	OutcomeSanitizedFallback = "sanitized_fallback"
	OutcomeBlocked           = "blocked"
)

type HTTPDoer interface {
	Do(*http.Request) (*http.Response, error)
}

type Client struct {
	config  config.Config
	http    HTTPDoer
	breaker *breaker
}

type Record struct {
	ID         string
	Kind       string
	Source     string
	SourceKind string
	Text       string
}

type Request struct {
	Records    []Record
	TaskPrompt string
}

type Response struct {
	RequestID       string
	SelectionID     string
	Outcome         string
	RenderedContext string
	TokensBefore    int
	TokensAfter     int
	TokensSaved     int
	EngineLatencyMS float64
	FallbackUsed    bool
	Selected        []SelectedRecord
	Instructions    []Instruction
}

// Instruction is one entry of the response's instructions[] block: the text to
// write back for an instruction record.
type Instruction struct {
	RecordID       string
	Text           string
	SecurityAction string
}

type SelectedRecord struct {
	// RecordID is always the caller-supplied record ID from the Select API.
	RecordID string
	Excerpt  string
	// ChunkIndex is present only when the hosted API autochunked this record.
	// It is one-based on the wire and lets the plugin restore selected child
	// excerpts to their original OpenAI message in source order.
	ChunkIndex int
}

// DeliveryID is an internal, unique key for a selected excerpt. The Select API
// keeps the caller's record ID on every autochunked child and supplies a
// separate one-based chunk_index. The OpenAI rewriter needs one key per child,
// so it uses this temporary ID without changing the public wire contract.
func (record SelectedRecord) DeliveryID() string {
	if record.ChunkIndex > 0 {
		return fmt.Sprintf("%s#%d", record.RecordID, record.ChunkIndex)
	}
	return record.RecordID
}

// NewHTTPClient returns the HTTP client the plugin uses for the hosted API. It
// never follows redirects: the plugin makes one attempt per request, and
// following a 307 or 308 would send the request body again to another URL. A
// redirect is returned as a response and classified as a contract error.
func NewHTTPClient() *http.Client {
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func NewClient(cfg config.Config, httpClient HTTPDoer) *Client {
	if httpClient == nil {
		httpClient = NewHTTPClient()
	}
	return &Client{
		config:  cfg,
		http:    httpClient,
		breaker: newBreaker(cfg.BreakerFailures, cfg.BreakerCooldown, nil),
	}
}

// errInstructionKindUnsupported is a 400 unknown_record_kind from a service
// that predates the instruction record kind (2026-12).
var errInstructionKindUnsupported = errors.New("Needlepath does not accept instruction records")

// Select sends the request. A service that predates the instruction record
// kind rejects the whole call; the context records are then sent again
// without the instruction records, so they are still screened.
func (c *Client) Select(ctx context.Context, request Request) (Response, error) {
	response, err := c.selectOnce(ctx, request)
	if !errors.Is(err, errInstructionKindUnsupported) {
		return response, err
	}
	records := make([]Record, 0, len(request.Records))
	for _, record := range request.Records {
		if record.Kind != "instruction" {
			records = append(records, record)
		}
	}
	if len(records) == 0 || len(records) == len(request.Records) {
		return Response{}, err
	}
	request.Records = records
	return c.selectOnce(ctx, request)
}

func (c *Client) selectOnce(ctx context.Context, request Request) (Response, error) {
	if strings.TrimSpace(request.TaskPrompt) == "" {
		return Response{}, newError(ClassRequest, fmt.Errorf("task prompt is required"))
	}

	requestID := newRequestID()
	body, err := json.Marshal(c.wireRequest(request, requestID))
	if err != nil {
		return Response{}, newError(ClassRequest, fmt.Errorf("encode Needlepath request: %w", err))
	}
	if len(body) > maxRequestBytes {
		return Response{}, newError(ClassOversize, fmt.Errorf("Needlepath request exceeds %d bytes", maxRequestBytes))
	}

	admission, allowed := c.breaker.allow()
	if !allowed {
		return Response{}, newError(ClassCircuitOpen, fmt.Errorf("Needlepath circuit breaker is open"))
	}
	response, err := c.send(ctx, body, requestID)
	c.breaker.report(admission, err)
	return response, err
}

func (c *Client) send(ctx context.Context, body []byte, requestID string) (Response, error) {
	requestContext := ctx
	if c.config.Timeout > 0 {
		var cancel context.CancelFunc
		requestContext, cancel = context.WithTimeout(ctx, c.config.Timeout)
		defer cancel()
	}

	httpRequest, err := http.NewRequestWithContext(
		requestContext,
		http.MethodPost,
		strings.TrimRight(c.config.Endpoint, "/")+selectPath,
		bytes.NewReader(body),
	)
	if err != nil {
		return Response{}, newError(ClassRequest, fmt.Errorf("create Needlepath request: %w", err))
	}
	httpRequest.Header.Set("Authorization", "Bearer "+c.config.APIKey)
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Accept", "application/json")

	httpResponse, err := c.http.Do(httpRequest)
	if err != nil {
		return Response{}, newError(classForTransport(err), fmt.Errorf("call Needlepath: %w", err))
	}
	defer httpResponse.Body.Close()

	if httpResponse.StatusCode == http.StatusBadRequest {
		detail, _ := io.ReadAll(io.LimitReader(httpResponse.Body, 4096))
		if bytes.Contains(detail, []byte("unknown_record_kind")) {
			return Response{}, newError(ClassRequest, errInstructionKindUnsupported)
		}
	}
	if httpResponse.StatusCode < http.StatusOK || httpResponse.StatusCode >= http.StatusMultipleChoices {
		return Response{}, newError(
			classForStatus(httpResponse.StatusCode),
			fmt.Errorf("Needlepath returned HTTP %d", httpResponse.StatusCode),
		)
	}

	responseBody, err := io.ReadAll(io.LimitReader(httpResponse.Body, maxResponseBytes+1))
	if err != nil {
		return Response{}, newError(classForTransport(err), fmt.Errorf("read Needlepath response: %w", err))
	}
	if len(responseBody) > maxResponseBytes {
		return Response{}, newError(ClassOversize, fmt.Errorf("Needlepath response exceeds %d bytes", maxResponseBytes))
	}

	response, err := decodeResponse(responseBody, requestID)
	if err != nil {
		return Response{}, newError(ClassContract, err)
	}
	response.SelectionID = httpResponse.Header.Get("X-Needlepath-Selection-Id")
	return response, nil
}

func (c *Client) wireRequest(request Request, requestID string) map[string]any {
	records := make([]map[string]any, 0, len(request.Records))
	for _, record := range request.Records {
		records = append(records, map[string]any{
			"id":          record.ID,
			"kind":        record.Kind,
			"source":      record.Source,
			"source_kind": record.SourceKind,
			"text":        record.Text,
		})
	}
	return map[string]any{
		"request_id": requestID,
		"records":    records,
		"task": map[string]any{
			"prompt": request.TaskPrompt,
		},
		"budget": map[string]any{
			"max_context_tokens":  c.config.MaxContextTokens,
			"capacity_cap_tokens": c.config.CapacityTokens,
			"operating_point":     c.config.OperatingPoint,
			"autochunk":           c.config.Autochunk,
		},
		"render":            true,
		"render_format":     "plain",
		"return_per_record": true,
		"security_mode":     securityMode(c.config.Mode),
	}
}

func securityMode(mode config.Mode) string {
	switch mode {
	case config.ModeShadow:
		return "audit"
	case config.ModeQuarantine:
		return "quarantine"
	case config.ModeEnforce:
		return "enforce"
	default:
		return "off"
	}
}

func decodeResponse(raw []byte, expectedRequestID string) (Response, error) {
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return Response{}, fmt.Errorf("decode Needlepath response: %w", err)
	}

	requestID, ok := body["request_id"].(string)
	if !ok || strings.TrimSpace(requestID) == "" {
		return Response{}, fmt.Errorf("invalid Needlepath response: request_id is required")
	}
	if requestID != expectedRequestID {
		return Response{}, fmt.Errorf("invalid Needlepath response: request_id does not match request")
	}
	renderedContext, ok := body["rendered_context"].(string)
	if !ok {
		return Response{}, fmt.Errorf("invalid Needlepath response: rendered_context is required")
	}
	tokensBefore, err := requiredInt(body, "tokens_before")
	if err != nil {
		return Response{}, err
	}
	tokensAfter, err := requiredInt(body, "tokens_after")
	if err != nil {
		return Response{}, err
	}
	tokensSaved, err := requiredInt(body, "tokens_saved")
	if err != nil {
		return Response{}, err
	}
	outcome, ok := body["outcome"].(string)
	if !ok || strings.TrimSpace(outcome) == "" {
		return Response{}, fmt.Errorf("invalid Needlepath response: outcome is required")
	}
	fallbackUsed, ok := body["fallback_used"].(bool)
	if !ok {
		return Response{}, fmt.Errorf("invalid Needlepath response: fallback_used is required")
	}

	response := Response{
		RequestID:       requestID,
		RenderedContext: renderedContext,
		TokensBefore:    tokensBefore,
		TokensAfter:     tokensAfter,
		TokensSaved:     tokensSaved,
		Outcome:         outcome,
		FallbackUsed:    fallbackUsed,
	}
	if latency, ok := number(body["engine_latency_ms"]); ok {
		response.EngineLatencyMS = latency
	}
	selected, err := decodeSelected(body["selected"])
	if err != nil {
		return Response{}, err
	}
	response.Selected = selected
	if entries, ok := body["instructions"].([]any); ok {
		for _, value := range entries {
			entry, ok := value.(map[string]any)
			if !ok {
				continue
			}
			recordID, _ := entry["record_id"].(string)
			text, textOK := entry["text"].(string)
			action, _ := entry["security_action"].(string)
			if recordID == "" || !textOK {
				continue
			}
			response.Instructions = append(response.Instructions, Instruction{RecordID: recordID, Text: text, SecurityAction: action})
		}
	}
	return response, nil
}

func decodeSelected(value any) ([]SelectedRecord, error) {
	if value == nil {
		return nil, nil
	}
	items, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("invalid Needlepath response: selected must be an array")
	}
	selected := make([]SelectedRecord, 0, len(items))
	for _, item := range items {
		record, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("invalid Needlepath response: selected item must be an object")
		}
		recordID, ok := record["record_id"].(string)
		if !ok || recordID == "" {
			return nil, fmt.Errorf("invalid Needlepath response: selected record_id is required")
		}
		excerpt, ok := record["excerpt"].(string)
		if !ok {
			return nil, fmt.Errorf("invalid Needlepath response: selected excerpt is required")
		}
		chunkIndex, err := optionalPositiveInt(record, "chunk_index")
		if err != nil {
			return nil, err
		}
		selected = append(selected, SelectedRecord{
			RecordID:   recordID,
			Excerpt:    excerpt,
			ChunkIndex: chunkIndex,
		})
	}
	return selected, nil
}

func optionalPositiveInt(body map[string]any, field string) (int, error) {
	value, found := body[field]
	if !found {
		return 0, nil
	}
	number, ok := number(value)
	if !ok || number < 1 || number != float64(int(number)) {
		return 0, fmt.Errorf("invalid Needlepath response: %s must be a positive integer", field)
	}
	return int(number), nil
}

func requiredInt(body map[string]any, field string) (int, error) {
	value, ok := number(body[field])
	if !ok {
		return 0, fmt.Errorf("invalid Needlepath response: %s is required", field)
	}
	return int(value), nil
}

func number(value any) (float64, bool) {
	number, ok := value.(float64)
	return number, ok
}

func newRequestID() string {
	var entropy [16]byte
	if _, err := rand.Read(entropy[:]); err == nil {
		return "tyk-" + hex.EncodeToString(entropy[:])
	}
	return fmt.Sprintf("tyk-%d", time.Now().UnixNano())
}
