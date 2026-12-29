package worker

import (
	"context"
	"fmt"
	"net/url"
	"os/exec"
	"runtime/debug"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mediusfy/modulex/provenance"
	"github.com/mediusfy/modulex/services/prreview/engine"
	"github.com/mediusfy/modulex/services/prreview/webhook"
)

const (
	// The hosted Debian worker installs Git here. Do not search the tenant checkout.
	workerGit         = "/usr/bin/git"
	queued            = "queued"
	running           = "running"
	completed         = "completed"
	blocked           = "blocked"
	statusPass        = string(provenance.StatusPass)
	statusFail        = string(provenance.StatusFail)
	statusUnavailable = string(provenance.StatusUnavailable)
	commentMarker     = "<!-- modulex-prreview:comment -->"
)

type report struct {
	sha, state, pr, site, model, stage, change string
	files                                      []string
	elapsed                                    time.Duration
	checks                                     []provenance.VerificationResult
	commentary                                 string
	evidence                                   *verification
}

func newReport(req webhook.ReviewRequest, sha, site string) *report {
	return &report{sha: sha, state: queued, stage: "Preparing the checkout", site: strings.TrimRight(site, "/"),
		pr: fmt.Sprintf("https://github.com/%s/%s/pull/%d", url.PathEscape(req.Owner), url.PathEscape(req.Repo), req.PRNumber)}
}

func changedFiles(ctx context.Context, dir string) ([]string, error) {
	out, err := exec.CommandContext(ctx, workerGit, "-C", dir, "diff", "--name-only", "-z", engine.BaseRefName+"...HEAD", "--").Output()
	if err != nil {
		return nil, fmt.Errorf("%w: listing changed files: %w", errGit, err)
	}
	if len(out) == 0 {
		return []string{}, nil
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"), nil
}

// Only the conventional commit prefix leaves the checkout.
func changeType(ctx context.Context, dir string) (string, error) {
	out, err := exec.CommandContext(ctx, workerGit, "-C", dir, "log", "-1", "--format=%s", "HEAD").Output()
	if err != nil {
		return "", fmt.Errorf("%w: reading latest subject: %w", errGit, err)
	}
	prefix, _, ok := strings.Cut(string(out), ":")
	if !ok {
		return "", nil
	}
	kind, _, _ := strings.Cut(prefix, "(")
	return map[string]string{"fix": "Bug fix", "feat": "Feature", "refactor": "Refactor", "docs": "Documentation", "test": "Tests"}[strings.TrimSuffix(kind, "!")], nil
}

// Break mentions, Markdown fences and table delimiters in PR-controlled text.
func inline(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "|", "&#124;", "@", "@\u200b", "`", "ˋ", "[", "&#91;", "]", "&#93;", "\\", "&#92;").Replace(s)
}

func limited(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit]) + "…"
}

func (r *report) render() string {
	var b strings.Builder
	evidence := r.pr + "/checks"
	if r.evidence != nil && r.evidence.Report != "" {
		evidence = r.evidence.Report
	}
	if r.pr != "" {
		fmt.Fprintf(&b, "[**Explain Change ↗**](%s/files) · [**Review Evidence ↗**](%s)\n\n", r.pr, evidence)
	}
	title := "Modulex PR review"
	if r.state == running {
		title = "Analyzing PR"
	}
	fmt.Fprintf(&b, "## %s — `%s` · %s\n\n", title, inline(shortSHA(r.sha)), r.state)
	r.writeProgress(&b)
	r.metadata(&b)
	r.table(&b)
	if r.evidence != nil {
		r.evidence.write(&b)
	}
	if r.commentary != "" {
		b.WriteString("<details><summary>AI commentary</summary>\n\n")
		text := strings.ReplaceAll(sanitizeCommentary(r.commentary), "<", "&lt;")
		b.WriteString(limited(text, 12000))
		b.WriteString("\n\n</details>\n\n")
	}
	b.WriteString("<sub>Modulex hosted PR review · Updated in place on new pushes.</sub>\n")
	b.WriteString(commentMarker)
	b.WriteByte('\n')
	return b.String()
}

func (r *report) writeProgress(b *strings.Builder) {
	if r.state != running && r.state != queued {
		if r.stage != "" {
			fmt.Fprintf(b, "> [!WARNING]\n> %s\n\n", r.stage)
		}
		return
	}
	if r.site != "" {
		name := "reviewing"
		if r.state == queued {
			name = "waiting"
		}
		fmt.Fprintf(b, "![%s](%s/%s.svg)\n\n", r.state, r.site, name)
	}
	fmt.Fprintf(b, "%s", r.stage)
	if r.files != nil {
		fmt.Fprintf(b, " · %s", fileCount(len(r.files)))
	}
	b.WriteString("…\n\n")
}

func fileCount(count int) string {
	if count == 1 {
		return "1 changed file"
	}
	return fmt.Sprintf("%d changed files", count)
}

func (r *report) metadata(b *strings.Builder) {
	version := "Modulex"
	if build, ok := debug.ReadBuildInfo(); ok && build.Main.Version != "" && build.Main.Version != "(devel)" {
		version += " " + build.Main.Version
	}
	fmt.Fprintf(b, "<details><summary>Review info</summary>\n\nCommit `%s` · %s · %s", inline(r.sha), inline(version), r.elapsed.Round(time.Second))
	if r.model != "" {
		fmt.Fprintf(b, " · Model `%s`", inline(r.model))
	}
	b.WriteString("\n\n</details>\n\n")
	if r.files != nil {
		fmt.Fprintf(b, "<details><summary>Walkthrough · %s</summary>\n\n", fileCount(len(r.files)))
		if r.change != "" {
			fmt.Fprintf(b, "**Latest commit** · `%s`\n\n", r.change)
		}
		for _, file := range r.files[:min(len(r.files), 20)] {
			fmt.Fprintf(b, "- `%s`\n", limited(inline(file), 180))
		}
		if len(r.files) > 20 {
			fmt.Fprintf(b, "- And %d more in Explain Change\n", len(r.files)-20)
		}
		b.WriteString("\n</details>\n\n")
	}
	if len(r.checks) == 0 {
		return
	}
	risk := r.riskLevel()
	fmt.Fprintf(b, "<details><summary>Security architecture risk · %s · Partial coverage · %s</summary>\n\n", risk, inline(shortSHA(r.sha)))
	b.WriteString("This signal covers secret patterns and protected paths only. Passing these checks cannot rule out authorization flaws, runtime regressions or missing tests.\n\n</details>\n\n")
}

func (r *report) riskLevel() string {
	risk := "Low"
	if len(r.checks) < 2 {
		risk = "Unknown"
	}
	for _, c := range r.checks {
		if c.Status == provenance.StatusFail {
			risk = "High"
			if c.Name == "check-protected-paths" {
				risk = "Medium"
			}
			break
		}
		if c.Status != provenance.StatusPass {
			risk = "Unknown"
		}
	}
	return risk
}

func (r *report) statusLabel(status string) string {
	if r.site != "" {
		switch status {
		case running:
			return "![running](" + r.site + "/checking.svg) running"
		case statusFail, blocked, statusUnavailable:
			return "![warning](" + r.site + "/blocked.svg) " + status
		case statusPass:
			return "✅ pass"
		}
	}
	return inline(status)
}

func (r *report) table(b *strings.Builder) {
	b.WriteString("| Check | Category | Status |\n|---|---|---|\n")
	if len(r.checks) == 0 {
		status := r.statusLabel(r.state)
		fmt.Fprintf(b, "| check-secrets | secret_scan | %s |\n| check-protected-paths | protected_paths | %s |\n", status, status)
	}
	passed := 0
	for _, c := range r.checks {
		fmt.Fprintf(b, "| %s | %s | %s |\n", inline(c.Name), inline(string(c.Category)), r.statusLabel(string(c.Status)))
		if c.Status == provenance.StatusPass {
			passed++
		}
	}
	if r.evidence != nil {
		fmt.Fprintf(b, "| verify-scenarios | scenario_verification | %s |\n", r.statusLabel(r.evidence.status()))
	}
	b.WriteString("\n")
	if len(r.checks) == 0 {
		return
	}
	fmt.Fprintf(b, "**Engine checks** · %d of %d passed\n\n", passed, len(r.checks))
	if slices.ContainsFunc(r.checks, func(c provenance.VerificationResult) bool { return c.Status == provenance.StatusFail }) {
		b.WriteString("**Some checks failed.**\n\n")
	}
	for _, c := range r.checks {
		if c.Status == provenance.StatusPass {
			continue
		}
		detail := c.Message
		if detail == "" {
			detail = c.Reason
		}
		fmt.Fprintf(b, "<details><summary>%s</summary>\n\n```\n%s\n```\n</details>\n\n", inline(c.Name), limited(escapeUntrusted(detail), 4000))
	}
}

// ComposeComment renders a terminal review with no external evidence.
func ComposeComment(sha string, results []provenance.VerificationResult, commentary string) string {
	r := report{sha: sha, checks: results, commentary: commentary}
	r.finish()
	return r.render()
}

func (r *report) finish() {
	r.stage = ""
	r.state = completed
	for _, c := range r.checks {
		if c.Status != provenance.StatusPass {
			r.state = blocked
		}
	}
	if len(r.checks) == 0 || r.evidence != nil && r.evidence.status() != "pass" {
		r.state = blocked
		if r.evidence.pending() {
			r.stage = "Verification still running at the last update."
			if r.evidence.Report != "" {
				r.stage += " Open Review Evidence for the latest result."
			}
		}
	}
}
