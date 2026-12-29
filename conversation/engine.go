package conversation

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/GrayCodeAI/relay/provider/core"
	"github.com/GrayCodeAI/relay/storage"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("relay/conversation")

type Engine struct {
	store    storage.Store
	provider core.Provider
}

func New(store storage.Store, provider core.Provider) *Engine {
	return &Engine{store: store, provider: provider}
}

type PromptOpts struct {
	Model        string
	SystemPrompt string
	Tools        []core.RelayTool
	MaxTokens    int
	Temperature  *float64
}

type Event struct {
	Type    string `json:"type"`
	Content string `json:"content,omitempty"`
	NodeID  string `json:"node_id,omitempty"`
	Error   string `json:"error,omitempty"`
}

const (
	EventDelta     = "delta"
	EventDone      = "done"
	EventNodeSaved = "node_saved"
	EventError     = "error"
	EventWarning   = "warning" // Content holds a non-terminal provider diagnostic.
)

func (e *Engine) Prompt(ctx context.Context, message string, opts PromptOpts) (<-chan Event, error) {
	ctx, span := tracer.Start(
		ctx, "conversation.Prompt",
		trace.WithAttributes(
			attribute.String("model", opts.Model),
			attribute.Int("message_length", len(message)),
		),
	)

	rootID := uuid.New().String()
	rootNode := &storage.Node{
		ID:           rootID,
		RootID:       rootID,
		Sequence:     0,
		NodeType:     storage.NodeTypeUser,
		Content:      message,
		Status:       "completed",
		Title:        generateTitle(message),
		Model:        opts.Model,
		SystemPrompt: opts.SystemPrompt,
		CreatedAt:    time.Now(),
	}
	if err := e.store.CreateNode(ctx, rootNode); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		span.End()
		return nil, fmt.Errorf("conversation: create root: %w", err)
	}

	messages := []core.RelayMessage{{Role: "user", Content: message}}
	ch, err := e.streamAndSave(ctx, rootNode, messages, opts)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		span.End()
		return nil, err
	}
	span.SetStatus(codes.Ok, "")
	span.End()
	return ch, nil
}

func (e *Engine) PromptFrom(ctx context.Context, parentNodeID, message string, opts PromptOpts) (<-chan Event, error) {
	ctx, span := tracer.Start(
		ctx, "conversation.PromptFrom",
		trace.WithAttributes(
			attribute.String("parent_node_id", parentNodeID),
			attribute.String("model", opts.Model),
			attribute.Int("message_length", len(message)),
		),
	)

	ancestors, err := e.store.GetAncestors(ctx, parentNodeID)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		span.End()
		return nil, fmt.Errorf("conversation: get ancestors: %w", err)
	}
	if len(ancestors) == 0 {
		span.SetStatus(codes.Error, "node not found")
		span.End()
		return nil, fmt.Errorf("conversation: node not found: %s", parentNodeID)
	}

	root := ancestors[0]
	lastNode := ancestors[len(ancestors)-1]

	if opts.Model == "" {
		opts.Model = root.Model
	}
	if opts.SystemPrompt == "" {
		opts.SystemPrompt = root.SystemPrompt
	}

	userNode := &storage.Node{
		ID:       uuid.New().String(),
		ParentID: parentNodeID,
		RootID:   root.ID,
		Sequence: lastNode.Sequence + 1,
		NodeType: storage.NodeTypeUser,
		Content:  message,
		Status:   "completed",
	}
	if err := e.store.CreateNode(ctx, userNode); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		span.End()
		return nil, fmt.Errorf("conversation: create user node: %w", err)
	}

	if resultIDs := extractToolResultIDsFromContent(message); len(resultIDs) > 0 {
		_ = e.store.IndexToolIDs(ctx, userNode.ID, resultIDs, "result")
	}

	ancestorIDs := make([]string, len(ancestors)+1)
	for i, a := range ancestors {
		ancestorIDs[i] = a.ID
	}
	ancestorIDs[len(ancestors)] = userNode.ID

	orphans, err := e.store.GetOrphanedToolUses(ctx, ancestorIDs)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		span.End()
		return nil, fmt.Errorf("conversation: check orphaned tool uses: %w", err)
	}
	if len(orphans) > 0 {
		ancestors = injectSyntheticToolResults(ancestors, orphans)
	}

	messages := buildMessages(ancestors)
	messages = append(messages, core.RelayMessage{Role: "user", Content: message})

	ch, err := e.streamAndSave(ctx, userNode, messages, opts)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		span.End()
		return nil, err
	}
	span.SetStatus(codes.Ok, "")
	span.End()
	return ch, nil
}

func (e *Engine) ResolveNode(ctx context.Context, ref string) (*storage.Node, error) {
	node, err := e.store.GetNode(ctx, ref)
	if err == nil {
		return node, nil
	}
	node, err = e.store.GetNodeByPrefix(ctx, ref)
	if err == nil {
		return node, nil
	}
	return e.store.GetNodeByAlias(ctx, ref)
}

func (e *Engine) ListConversations(ctx context.Context) ([]*storage.Node, error) {
	return e.store.ListRootNodes(ctx)
}

func (e *Engine) GetSubtree(ctx context.Context, id string) ([]*storage.Node, error) {
	return e.store.GetSubtree(ctx, id)
}

func (e *Engine) DeleteNode(ctx context.Context, id string) error {
	return e.store.DeleteNode(ctx, id)
}

const defaultGroupBudgetMultiplier = 4

// Providers supplied by a host can return raw streams. Apply the same
// cancellation, truncation and single-terminal rules as built-in providers.
func (e *Engine) openStream(ctx context.Context, messages []core.RelayMessage, opts core.ChatOptions) (*core.StreamResult, error) {
	sr, err := e.provider.StreamChat(ctx, messages, opts)
	if err != nil {
		sr.Close()
		return nil, err
	}
	if sr == nil || sr.Events == nil {
		sr.Close()
		return nil, fmt.Errorf("provider returned no event stream")
	}
	return core.CoordinateStreamResult(ctx, sr), nil
}

func (e *Engine) streamAndSave(ctx context.Context, parentNode *storage.Node, messages []core.RelayMessage, opts PromptOpts) (<-chan Event, error) {
	if e.provider == nil {
		return nil, fmt.Errorf("conversation: engine has no provider")
	}
	_, span := tracer.Start(
		ctx, "conversation.streamAndSave",
		trace.WithAttributes(
			attribute.String("model", opts.Model),
			attribute.String("provider", e.provider.Name()),
			attribute.Int("message_count", len(messages)),
		),
	)

	maxTokens := opts.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 4096
	}

	chatOpts := core.ChatOptions{
		Model:       opts.Model,
		System:      opts.SystemPrompt,
		MaxTokens:   maxTokens,
		Temperature: opts.Temperature,
		Tools:       opts.Tools,
	}

	sr, err := e.openStream(ctx, messages, chatOpts)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		span.End()
		return nil, fmt.Errorf("conversation: stream: %w", err)
	}

	groupBudget := maxTokens * defaultGroupBudgetMultiplier
	events := make(chan Event, 100)

	go func() {
		defer close(events)
		defer span.End()

		var (
			groupID         string
			accumulatedText string
			cumulativeOut   int
			currentParent   = parentNode
			currentSR       = sr
			lastSavedID     string
		)
		defer func() { currentSR.Close() }()

		emit := func(event Event) bool {
			select {
			case events <- event:
				return true
			case <-ctx.Done():
				return false
			}
		}
		fail := func(message string) {
			span.SetStatus(codes.Error, "conversation stream failed")
			// Report cancellation to callers still draining the channel,
			// without waiting on an abandoned, full output buffer.
			event := Event{Type: EventError, Error: message, NodeID: lastSavedID}
			select {
			case events <- event:
			default:
				emit(event)
			}
		}

		for {
			var fullTextBuilder strings.Builder
			var usage *core.RelayUsage
			var stopReason string
			var finished bool
			start := time.Now()

			for evt := range currentSR.Events {
				if evt.Usage != nil {
					usage = core.MergeUsage(usage, evt.Usage)
				}
				switch evt.Type {
				case "content":
					fullTextBuilder.WriteString(evt.Content)
					if !emit(Event{Type: EventDelta, Content: evt.Content}) {
						return
					}
				case "done":
					finished = true
					stopReason = evt.StopReason
				case "error", "warning", "cancelled", "canceled":
					if evt.Type == "warning" || (evt.Type == "error" && evt.Warning != "") {
						if !emit(Event{Type: EventWarning, Content: cmp.Or(evt.Warning, evt.Content, evt.Error)}) {
							return
						}
						continue
					}
					fail(cmp.Or(evt.Error, "provider stream "+evt.Type))
					return
				}
			}
			if !finished {
				fail(core.ErrStreamTruncated.Error())
				return
			}

			fullText := fullTextBuilder.String()
			accumulatedText += fullText
			// An unmetered max_tokens response still consumes one request's
			// allowance. Keep the estimate out of persisted usage.
			if usage != nil && usage.CompletionTokens > 0 {
				cumulativeOut += usage.CompletionTokens
			} else {
				cumulativeOut += maxTokens
			}
			shouldContinue := stopReason == "max_tokens" && fullText != "" && cumulativeOut < groupBudget
			if shouldContinue && groupID == "" {
				groupID = uuid.New().String()
			}

			assistantNode := &storage.Node{
				ID:            uuid.New().String(),
				ParentID:      currentParent.ID,
				RootID:        currentParent.RootID,
				Sequence:      currentParent.Sequence + 1,
				NodeType:      storage.NodeTypeAssistant,
				Content:       accumulatedText,
				OutputGroupID: groupID,
				Model:         opts.Model,
				Provider:      e.provider.Name(),
				StopReason:    stopReason,
				LatencyMs:     int(time.Since(start).Milliseconds()),
				Status:        "completed",
				CreatedAt:     time.Now(),
			}
			if usage != nil {
				assistantNode.TokensIn = usage.PromptTokens
				assistantNode.TokensOut = usage.CompletionTokens
				assistantNode.TokensReasoning = usage.ThinkingTokens
				assistantNode.TokensCacheRead = usage.CacheReadTokens
				assistantNode.TokensCacheCreation = usage.CacheCreationTokens
			}
			if err := e.store.CreateNode(ctx, assistantNode); err != nil {
				fail(err.Error())
				return
			}
			if toolUseIDs := extractToolUseIDsFromContent(assistantNode.Content); len(toolUseIDs) > 0 {
				_ = e.store.IndexToolIDs(ctx, assistantNode.ID, toolUseIDs, "use")
			}

			lastSavedID = assistantNode.ID
			if !shouldContinue {
				emit(Event{Type: EventDone, NodeID: lastSavedID})
				return
			}

			currentParent = assistantNode

			contMessages := make([]core.RelayMessage, len(messages), len(messages)+1)
			copy(contMessages, messages)
			contMessages = append(contMessages, core.RelayMessage{Role: "assistant", Content: accumulatedText})

			currentSR.Close()
			contSR, contErr := e.openStream(ctx, contMessages, chatOpts)
			if contErr != nil {
				fail(contErr.Error())
				return
			}
			currentSR = contSR
		}
	}()

	return events, nil
}

func buildMessages(nodes []*storage.Node) []core.RelayMessage {
	// Ancestors arrive root first. Each assistant continuation stores the
	// entire answer so far, so only the last one belongs in this branch.
	last := make(map[string]int)
	for i, n := range nodes {
		if n.NodeType == storage.NodeTypeAssistant && n.OutputGroupID != "" {
			last[n.OutputGroupID] = i
		}
	}
	var raw []struct {
		role string
		node *storage.Node
	}
	for i, n := range nodes {
		if n.NodeType == storage.NodeTypeAssistant && n.OutputGroupID != "" && last[n.OutputGroupID] != i {
			continue
		}
		var role string
		switch n.NodeType {
		case storage.NodeTypeToolCall:
			role = "tool_call"
		case storage.NodeTypeToolResult:
			role = "tool_result"
		case storage.NodeTypeUser:
			role = "user"
		case storage.NodeTypeAssistant:
			role = "assistant"
		case storage.NodeTypeSystem:
			role = "system"
		default:
			continue
		}
		raw = append(raw, struct {
			role string
			node *storage.Node
		}{role, n})
	}

	var messages []core.RelayMessage
	for _, r := range raw {
		switch r.role {
		case "tool_call":
			msg := core.RelayMessage{Role: "assistant", Content: r.node.Content}
			if len(r.node.Metadata) > 0 {
				var meta struct {
					ToolID   string                 `json:"tool_id"`
					ToolName string                 `json:"tool_name"`
					Input    map[string]interface{} `json:"input"`
				}
				if err := json.Unmarshal(r.node.Metadata, &meta); err == nil {
					name := meta.ToolName
					if name == "" {
						name = meta.ToolID
					}
					if name != "" {
						msg.ToolUse = append(msg.ToolUse, core.ToolCall{
							ID:        meta.ToolID,
							Name:      name,
							Arguments: meta.Input,
						})
					}
				}
			}
			messages = append(messages, msg)
		case "tool_result":
			tr := core.ToolResult{Content: r.node.Content}
			if len(r.node.Metadata) > 0 {
				var meta struct {
					ToolUseID string `json:"tool_use_id"`
					IsError   bool   `json:"is_error"`
				}
				if err := json.Unmarshal(r.node.Metadata, &meta); err == nil && meta.ToolUseID != "" {
					tr.ToolUseID = meta.ToolUseID
					tr.IsError = meta.IsError
				}
			}
			// If the last message is a user message with tool results, append
			// this result to it rather than creating a separate message.
			if n := len(messages); n > 0 && messages[n-1].Role == "user" && len(messages[n-1].ToolResults) > 0 {
				messages[n-1].ToolResults = append(messages[n-1].ToolResults, tr)
			} else {
				messages = append(messages, core.RelayMessage{
					Role:        "user",
					ToolResults: []core.ToolResult{tr},
				})
			}
		default:
			messages = append(messages, core.RelayMessage{
				Role:    r.role,
				Content: r.node.Content,
			})
		}
	}
	return messages
}

func generateTitle(msg string) string {
	msg = strings.TrimSpace(msg)
	runes := []rune(msg)
	if len(runes) > 50 {
		return string(runes[:50]) + "..."
	}
	return msg
}
