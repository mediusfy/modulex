// Package flags reads A/B variants from flagd over OFREP (the mediusfy
// feature-flag service, OpenFeature + flagd) with the standard library only.
// It fails open: any error yields no variants, so reviews keep their defaults.
package flags

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/mediusfy/modulex/apperrors"
)

// Product is the flags.json metadata.product value this service reads; flags of
// other products are never returned.
const Product = "modulex"

// errStatus marks a non-200 answer from flagd.
const (
	errStatus   apperrors.Error = "flagd answered a non-OK status"
	errTooLarge apperrors.Error = "flagd answer exceeds the size limit"
)

const (
	evaluatePath   = "/ofrep/v1/evaluate/flags"
	maxBody        = 1 << 20
	defaultTimeout = 2 * time.Second
)

// Client evaluates every flag in one bulk OFREP request per call.
type Client struct {
	// BaseURL is flagd's OFREP origin, e.g. http://100.x.y.z:8016.
	BaseURL string
	// Keys, when non-empty, limits the result to these flag keys.
	Keys []string
	HTTP *http.Client
	Log  *slog.Logger
}

// FromEnv builds a client from FLAGD_OFREP_URL and EXPERIMENT_FLAGS (comma
// separated keys). It returns nil when FLAGD_OFREP_URL is unset: no flags.
func FromEnv(log *slog.Logger) *Client {
	base := strings.TrimRight(os.Getenv("FLAGD_OFREP_URL"), "/")
	if base == "" {
		return nil
	}
	var keys []string
	for k := range strings.SplitSeq(os.Getenv("EXPERIMENT_FLAGS"), ",") {
		if k = strings.TrimSpace(k); k != "" {
			keys = append(keys, k)
		}
	}
	return &Client{BaseURL: base, Keys: keys, HTTP: &http.Client{Timeout: defaultTimeout}, Log: log}
}

type ofrepFlag struct {
	Key       string         `json:"key"`
	Variant   string         `json:"variant"`
	ErrorCode string         `json:"errorCode"`
	Metadata  map[string]any `json:"metadata"`
}

// Variants returns flag key -> served variant for targetingKey. A nil client,
// flagd being down or a malformed answer all return an empty map.
func (c *Client) Variants(ctx context.Context, targetingKey string) map[string]string {
	out := map[string]string{}
	if c == nil {
		return out
	}
	flags, err := c.evaluate(ctx, targetingKey)
	if err != nil {
		if c.Log != nil {
			c.Log.WarnContext(ctx, "feature flags unavailable; using defaults", "error", err)
		}
		return out
	}
	for _, f := range flags {
		if f.ErrorCode != "" || f.Variant == "" || f.Metadata["product"] != Product || !c.wanted(f.Key) {
			continue
		}
		out[f.Key] = f.Variant
	}
	return out
}

func (c *Client) wanted(key string) bool {
	if len(c.Keys) == 0 {
		return true
	}
	for _, k := range c.Keys {
		if k == key {
			return true
		}
	}
	return false
}

func (c *Client) evaluate(ctx context.Context, targetingKey string) ([]ofrepFlag, error) {
	payload, err := json.Marshal(map[string]any{"context": map[string]string{"targetingKey": targetingKey}})
	if err != nil {
		return nil, fmt.Errorf("encoding context: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+evaluatePath, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("building request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: defaultTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("calling flagd: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBody)) // drain so the connection can be reused
		return nil, fmt.Errorf("%w: HTTP %d", errStatus, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("reading flagd answer: %w", err)
	}
	if len(raw) > maxBody {
		return nil, errTooLarge
	}
	var parsed struct {
		Flags []ofrepFlag `json:"flags"`
	}
	// Unmarshal rejects anything after the first JSON value except whitespace.
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decoding flagd answer: %w", err)
	}
	return parsed.Flags, nil
}
