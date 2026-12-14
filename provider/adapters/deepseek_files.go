package adapters

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GrayCodeAI/relay/provider/core"
)

const (
	// MaxDeepSeekFileUploadBytes is DeepSeek's 128 MiB per-upload payload limit.
	MaxDeepSeekFileUploadBytes = 128 * 1024 * 1024
	// MinDeepSeekFileExpirySeconds is 1 hour.
	MinDeepSeekFileExpirySeconds = 3600
	// MaxDeepSeekFileExpirySeconds is 30 days.
	MaxDeepSeekFileExpirySeconds = 2592000

	uploadIndexFormatVersion = 3
)

// DeepSeekFileObject models a remote DeepSeek Files API entry.
type DeepSeekFileObject struct {
	ID        string `json:"id"`
	Filename  string `json:"filename"`
	MIMEType  string `json:"mime_type"`
	SizeBytes int64  `json:"size_bytes"`
	CreatedAt int64  `json:"created_at"` // Unix seconds
	ExpiresAt int64  `json:"expires_at,omitempty"`
}

// DeepSeekFilePage represents one cursor-paginated response from GET /files.
type DeepSeekFilePage struct {
	Data    []DeepSeekFileObject
	FirstID string
	LastID  string
	HasMore bool
}

// DeepSeekFilesClient calls DeepSeek's Files API for uploading, listing,
// retrieving, and deleting image attachments.
// Ported from DeepSeek-Harness dsh-llm-deepseek/files-api.
type DeepSeekFilesClient struct {
	BaseURL    string
	HTTPClient *http.Client
	Headers    http.Header
}

// NewDeepSeekFilesClient constructs a client bound to baseURL using Relay's pooled transport.
func NewDeepSeekFilesClient(baseURL, apiKey string) *DeepSeekFilesClient {
	h := http.Header{}
	h.Set("Authorization", "Bearer "+strings.TrimSpace(apiKey))
	return &DeepSeekFilesClient{
		BaseURL:    strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		HTTPClient: core.NewPooledHTTPClient(core.DefaultRequestTimeout),
		Headers:    h,
	}
}

func (c *DeepSeekFilesClient) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return core.NewPooledHTTPClient(core.DefaultRequestTimeout)
}

func (c *DeepSeekFilesClient) do(ctx context.Context, method, path string, body io.Reader, contentType string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return nil, &core.CodedError{
			Snapshot: core.FailureSnapshot{Message: err.Error(), Code: core.FailureCodeInvalidRequest},
			Cause:    err,
		}
	}
	for k, vals := range c.Headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if ua := req.Header.Get("User-Agent"); ua == "" {
		req.Header.Set("User-Agent", core.UserAgent())
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &core.CodedError{
			Snapshot: core.FailureSnapshot{
				Message: fmt.Sprintf("DeepSeek Files API request failed: %v", err),
				Code:    core.FailureCodeTransport,
			},
			Cause: err,
		}
	}
	defer func() { _ = resp.Body.Close() }()

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if readErr != nil {
		return nil, readErr
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return raw, nil
	}

	detail, _ := core.ParseProviderError(io.NopCloser(bytes.NewReader(raw)))
	retryAfter, _ := core.ParseRetryAfterHeader(resp.Header)
	return nil, &core.CodedError{
		Snapshot: core.FailureSnapshot{
			Message:    fmt.Sprintf("DeepSeek Files API error (HTTP %d): %s", resp.StatusCode, firstNonEmpty(detail.Message, string(raw))),
			Code:       core.ClassifyFailureCode(resp.StatusCode, detail),
			Status:     resp.StatusCode,
			RetryAfter: retryAfter,
			RequestID:  core.ExtractRequestID(resp.Header),
		},
	}
}

// Upload sends data to POST /files with an explicit created_at-anchored expiry.
func (c *DeepSeekFilesClient) Upload(ctx context.Context, data []byte, mimeType, filename string, expiresAfterSeconds int64) (DeepSeekFileObject, error) {
	if int64(len(data)) > MaxDeepSeekFileUploadBytes {
		return DeepSeekFileObject{}, &core.CodedError{
			Snapshot: core.FailureSnapshot{Message: "DeepSeek Files API upload exceeds 128 MiB.", Code: core.FailureCodeInvalidRequest},
		}
	}
	if expiresAfterSeconds < MinDeepSeekFileExpirySeconds || expiresAfterSeconds > MaxDeepSeekFileExpirySeconds {
		return DeepSeekFileObject{}, &core.CodedError{
			Snapshot: core.FailureSnapshot{Message: "DeepSeek file expiry must be between 3600 and 2592000 seconds.", Code: core.FailureCodeInvalidRequest},
		}
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("expires_after[anchor]", "created_at")
	_ = mw.WriteField("expires_after[seconds]", strconv.FormatInt(expiresAfterSeconds, 10))
	hdr := textproto.MIMEHeader{}
	hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, filename))
	if mimeType != "" {
		hdr.Set("Content-Type", mimeType)
	}
	part, err := mw.CreatePart(hdr)
	if err != nil {
		return DeepSeekFileObject{}, err
	}
	if _, err := part.Write(data); err != nil {
		return DeepSeekFileObject{}, err
	}
	if err := mw.Close(); err != nil {
		return DeepSeekFileObject{}, err
	}

	raw, err := c.do(ctx, http.MethodPost, "/files", &buf, mw.FormDataContentType())
	if err != nil {
		return DeepSeekFileObject{}, err
	}
	var obj DeepSeekFileObject
	if err := json.Unmarshal(raw, &obj); err != nil || obj.ID == "" {
		return DeepSeekFileObject{}, &core.CodedError{
			Snapshot: core.FailureSnapshot{Message: "DeepSeek Files API upload returned malformed JSON", Code: core.FailureCodeMalformedResponse},
			Cause:    err,
		}
	}
	if obj.ExpiresAt == 0 && obj.CreatedAt > 0 {
		obj.ExpiresAt = obj.CreatedAt + expiresAfterSeconds
	}
	return obj, nil
}

// List fetches one cursor page from GET /files.
func (c *DeepSeekFilesClient) List(ctx context.Context, afterID string, limit int) (DeepSeekFilePage, error) {
	q := url.Values{}
	if afterID != "" {
		q.Set("after_id", afterID)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	path := "/files"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	raw, err := c.do(ctx, http.MethodGet, path, nil, "")
	if err != nil {
		return DeepSeekFilePage{}, err
	}
	var wire struct {
		Data    []DeepSeekFileObject `json:"data"`
		FirstID string               `json:"first_id"`
		LastID  string               `json:"last_id"`
		HasMore bool                 `json:"has_more"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil || wire.Data == nil {
		return DeepSeekFilePage{}, &core.CodedError{
			Snapshot: core.FailureSnapshot{Message: "DeepSeek Files API list returned malformed JSON", Code: core.FailureCodeMalformedResponse},
			Cause:    err,
		}
	}
	return DeepSeekFilePage{
		Data:    wire.Data,
		FirstID: wire.FirstID,
		LastID:  wire.LastID,
		HasMore: wire.HasMore,
	}, nil
}

// Retrieve fetches metadata for one uploaded file object.
func (c *DeepSeekFilesClient) Retrieve(ctx context.Context, fileID string) (DeepSeekFileObject, error) {
	raw, err := c.do(ctx, http.MethodGet, "/files/"+url.PathEscape(fileID), nil, "")
	if err != nil {
		return DeepSeekFileObject{}, err
	}
	var obj DeepSeekFileObject
	if err := json.Unmarshal(raw, &obj); err != nil || obj.ID == "" {
		return DeepSeekFileObject{}, &core.CodedError{
			Snapshot: core.FailureSnapshot{Message: "DeepSeek Files API retrieve returned malformed JSON", Code: core.FailureCodeMalformedResponse},
			Cause:    err,
		}
	}
	return obj, nil
}

// Delete removes one remote file object and validates the deletion acknowledgment.
func (c *DeepSeekFilesClient) Delete(ctx context.Context, fileID string) error {
	raw, err := c.do(ctx, http.MethodDelete, "/files/"+url.PathEscape(fileID), nil, "")
	if err != nil {
		return err
	}
	var wire struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil || wire.ID != fileID || wire.Type != "file_deleted" {
		return &core.CodedError{
			Snapshot: core.FailureSnapshot{Message: "DeepSeek Files API delete returned malformed confirmation", Code: core.FailureCodeMalformedResponse},
			Cause:    err,
		}
	}
	return nil
}

// DeepSeekFileScope derives a non-secret SHA-256 namespace tying cached file IDs
// to a specific endpoint and credential digest without storing raw secrets on disk.
func DeepSeekFileScope(baseURL, credentialDigestInput string) string {
	normBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	h := sha256.New()
	_, _ = h.Write([]byte(normBase))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(credentialDigestInput))
	return hex.EncodeToString(h.Sum(nil))
}

// DeepSeekUploadRecord maps one (scope, variantID) pair to a reusable remote file ID.
type DeepSeekUploadRecord struct {
	Scope        string `json:"scope"`
	AttachmentID string `json:"attachmentId"`
	VariantID    string `json:"variantId"`
	FileID       string `json:"fileId"`
	Bytes        int64  `json:"bytes"`
	CreatedAtMs  int64  `json:"createdAt"`
	ExpiresAtMs  int64  `json:"expiresAt"`
}

type storedUploadIndex struct {
	FormatVersion int                    `json:"formatVersion"`
	Records       []DeepSeekUploadRecord `json:"records"`
}

// DeepSeekUploadIndex is an atomic, 0600 JSON index storing remote DeepSeek file
// uploads for reuse across turns and sessions.
// Ported from DeepSeek-Harness dsh-llm-deepseek/upload-index.
type DeepSeekUploadIndex struct {
	mu   sync.Mutex
	path string
}

// NewDeepSeekUploadIndex opens or creates an index at filePath.
func NewDeepSeekUploadIndex(filePath string) *DeepSeekUploadIndex {
	return &DeepSeekUploadIndex{path: filePath}
}

func (r DeepSeekUploadRecord) reusable(nowMs, refreshMarginMs int64) bool {
	return r.ExpiresAtMs-nowMs > refreshMarginMs
}

func (idx *DeepSeekUploadIndex) loadLocked() (storedUploadIndex, error) {
	raw, err := os.ReadFile(idx.path) // #nosec G304 -- upload index path owned by local caller
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return storedUploadIndex{FormatVersion: uploadIndexFormatVersion}, nil
		}
		return storedUploadIndex{}, err
	}
	var parsed storedUploadIndex
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.FormatVersion != uploadIndexFormatVersion {
		// Treat corrupt or foreign-version index cleanly as empty (matches DSH load fallback).
		return storedUploadIndex{FormatVersion: uploadIndexFormatVersion}, nil
	}
	return parsed, nil
}

func (idx *DeepSeekUploadIndex) saveLocked(st storedUploadIndex) error {
	dir := filepath.Dir(idx.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp := fmt.Sprintf("%s.tmp.%d", idx.path, time.Now().UnixNano())
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, idx.path)
}

// Get returns a reusable upload record matching (scope, variantID), if present
// and remaining unexpired beyond refreshMarginMs.
func (idx *DeepSeekUploadIndex) Get(scope, variantID string, nowMs, refreshMarginMs int64) (DeepSeekUploadRecord, bool, error) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	st, err := idx.loadLocked()
	if err != nil {
		return DeepSeekUploadRecord{}, false, err
	}
	for _, rec := range st.Records {
		if rec.Scope == scope && rec.VariantID == variantID && rec.reusable(nowMs, refreshMarginMs) {
			return rec, true, nil
		}
	}
	return DeepSeekUploadRecord{}, false, nil
}

// Commit publishes candidate unless another writer already committed a reusable
// entry for the same (scope, variantID). Expired records are pruned on write.
func (idx *DeepSeekUploadIndex) Commit(candidate DeepSeekUploadRecord, nowMs, refreshMarginMs int64) (winning DeepSeekUploadRecord, accepted bool, err error) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	st, err := idx.loadLocked()
	if err != nil {
		return DeepSeekUploadRecord{}, false, err
	}
	kept := make([]DeepSeekUploadRecord, 0, len(st.Records)+1)
	for _, rec := range st.Records {
		if rec.Scope == candidate.Scope && rec.VariantID == candidate.VariantID && rec.reusable(nowMs, refreshMarginMs) {
			return rec, false, nil
		}
		if rec.reusable(nowMs, refreshMarginMs) && (rec.Scope != candidate.Scope || rec.VariantID != candidate.VariantID) {
			kept = append(kept, rec)
		}
	}
	kept = append(kept, candidate)
	if err := idx.saveLocked(storedUploadIndex{FormatVersion: uploadIndexFormatVersion, Records: kept}); err != nil {
		return DeepSeekUploadRecord{}, false, err
	}
	return candidate, true, nil
}

// Remove deletes exact (variantID, fileID) pairs within scope.
func (idx *DeepSeekUploadIndex) Remove(scope string, pairs [][2]string) error {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	st, err := idx.loadLocked()
	if err != nil {
		return err
	}
	rm := make(map[string]struct{}, len(pairs))
	for _, p := range pairs {
		rm[p[0]+"\x00"+p[1]] = struct{}{}
	}
	kept := make([]DeepSeekUploadRecord, 0, len(st.Records))
	changed := false
	for _, rec := range st.Records {
		if _, drop := rm[rec.VariantID+"\x00"+rec.FileID]; rec.Scope == scope && drop {
			changed = true
			continue
		}
		kept = append(kept, rec)
	}
	if !changed {
		return nil
	}
	return idx.saveLocked(storedUploadIndex{FormatVersion: uploadIndexFormatVersion, Records: kept})
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
