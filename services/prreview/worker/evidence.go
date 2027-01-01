package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/mediusfy/modulex/apperrors"
	"github.com/mediusfy/modulex/services/prreview/webhook"
)

// errInvalidVerification marks verification evidence that could not be
// fetched or did not validate.
const (
	errInvalidVerification apperrors.Error = "invalid verification"
	errVerificationRequest apperrors.Error = "verification request"
)

type scenario struct {
	Name, Status, Observed, Definition, Recording string
}

type verification struct {
	SHA, Report, Revise, Settings string
	Scenarios                     []scenario
}

// ValidOrigin allows an optional trusted HTTPS origin without credentials or Markdown delimiters.
func ValidOrigin(raw string) bool {
	if raw == "" {
		return true
	}
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && strings.TrimSuffix(raw, "/") == "https://"+u.Host && !strings.ContainsAny(raw, "()[]<>\\ \r\n\t")
}

func link(origin, raw string) string {
	if raw == "" || len(raw) > 250 {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(raw, "()<>\\ \r\n\t") {
		return ""
	}
	return strings.TrimSuffix(origin, "/") + u.EscapedPath()
}

func (w *Worker) readEvidence(ctx context.Context, req webhook.ReviewRequest, sha string) (*verification, error) {
	if w.EvidenceOrigin == "" {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	origin := w.EvidenceOrigin
	endpoint := strings.TrimSuffix(origin, "/") + "/v1/verification?" + url.Values{"owner": {req.Owner}, "repo": {req.Repo}, "pr": {fmt.Sprint(req.PRNumber)}, "sha": {sha}}.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errVerificationRequest, err)
	}
	client := http.Client{Transport: w.EvidenceTransport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("%w: read: %w", errVerificationRequest, err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			w.log().WarnContext(ctx, "closing evidence", logKeyError, err)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: HTTP %d", errInvalidVerification, resp.StatusCode)
	}
	const limit = 32 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("%w: response: %w", errInvalidVerification, err)
	}
	var v verification
	if len(data) > limit || json.Unmarshal(data, &v) != nil || v.SHA != sha || len(v.Scenarios) == 0 || len(v.Scenarios) > 20 {
		return nil, fmt.Errorf("%w: stale or mismatched", errInvalidVerification)
	}
	v.Report = link(origin, v.Report)
	v.Settings = link(origin, v.Settings)
	v.Revise = link(origin, v.Revise)
	for i := range v.Scenarios {
		s := &v.Scenarios[i]
		s.Definition = link(origin, s.Definition)
		s.Recording = link(origin, s.Recording)
		if s.Name == "" || len(s.Name) > 100 || len(s.Observed) > 400 || (s.Status != statusPass && s.Status != blocked && s.Status != running) {
			return nil, fmt.Errorf("%w: scenario %d", errInvalidVerification, i)
		}
	}
	return &v, nil
}

func (v *verification) pending() bool {
	return v != nil && slices.ContainsFunc(v.Scenarios, func(s scenario) bool { return s.Status == running })
}

func (v *verification) status() string {
	if v == nil || len(v.Scenarios) == 0 {
		return statusUnavailable
	}
	state := statusPass
	for _, s := range v.Scenarios {
		if s.Status == blocked {
			return blocked
		}
		if s.Status == running {
			state = running
		}
	}
	return state
}

func (v *verification) write(b *strings.Builder) {
	if len(v.Scenarios) == 0 {
		b.WriteString("Verification evidence unavailable for this commit.\n\n")
		return
	}
	counts := map[string]int{}
	var rows strings.Builder
	for _, s := range v.Scenarios {
		counts[s.Status]++
		name := limited(inline(s.Name), 120)
		if s.Definition != "" {
			name = "[" + name + "](" + s.Definition + ")"
		}
		observed := limited(inline(s.Observed), 450)
		if s.Recording != "" {
			observed += " · [Watch recording](" + s.Recording + ")"
		}
		fmt.Fprintf(&rows, "| %s | %s | %s |\n", s.Status, name, observed)
	}
	fmt.Fprintf(b, "<details><summary>Verify scenarios · %d of %d passed · %d running · %d blocked</summary>\n\n", counts[statusPass], len(v.Scenarios), counts[running], counts[blocked])
	b.WriteString("| Result | Scenario | Observed |\n|---|---|---|\n" + rows.String() + "\n</details>\n\n")
	var actions []string
	if v.Revise != "" {
		actions = append(actions, "[Revise scenarios]("+v.Revise+")")
	}
	if v.Settings != "" {
		actions = append(actions, "[Verify settings]("+v.Settings+")")
	}
	b.WriteString(strings.Join(actions, " · ") + "\n\n")
}

func (w *Worker) evidenceSnapshot(ctx context.Context, req webhook.ReviewRequest, sha string) *verification {
	v, err := w.readEvidence(ctx, req, sha)
	if err != nil {
		w.log().WarnContext(ctx, "verification unavailable", logKeyError, err)
		return &verification{}
	}
	return v
}

// The worker holds its lease while polling. Bound the total wait for subsequent snapshots.
func (w *Worker) refreshEvidence(ctx context.Context, req webhook.ReviewRequest, r *report, progress func()) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	const attempts = 3
	for range attempts {
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
		next := w.evidenceSnapshot(ctx, req, r.sha)
		if next.status() == statusUnavailable {
			return
		}
		before := r.evidence
		r.evidence = next
		if !next.pending() {
			return
		}
		if before == nil || !slices.Equal(before.Scenarios, next.Scenarios) {
			progress()
		}
	}
}
