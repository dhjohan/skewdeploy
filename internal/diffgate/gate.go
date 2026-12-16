package diffgate

import (
	"context"
	"errors"
	"sort"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/source"
)

// defaultMaxSchemaPaths bounds schema paths in one gate report. It is applied
// only after schema filtering, so unrelated changed paths cannot consume the
// report budget or hide a later schema path.
const defaultMaxSchemaPaths = 1024

// Evaluator applies the Tier 0 gate to a read-only status result.
type Evaluator struct {
	reader   source.StatusReader
	maxPaths int
}

// NewEvaluator returns a gate evaluator using the default report bound.
func NewEvaluator(reader source.StatusReader) *Evaluator {
	return &Evaluator{reader: reader, maxPaths: defaultMaxSchemaPaths}
}

// Evaluate returns a versioned gate report and a non-nil error when evaluation
// could not complete. A non-nil error never means compatibility success.
func (e *Evaluator) Evaluate(ctx context.Context, repoDir string) (domain.GateReport, error) {
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return domain.NewErrorReport(domain.ErrorKindTimeout, "evaluation deadline exceeded"), err
		}
		return domain.NewCancelledReport(), err
	}

	result, err := e.reader.Status(ctx, repoDir)
	if err != nil {
		return errorReport(err), err
	}

	paths := make([]string, 0, min(len(result.Paths), e.maxPaths))
	seen := make(map[string]struct{}, len(result.Paths))
	truncated := false

	for _, raw := range result.Paths {
		normalized, normalizeErr := domain.NormalizeRepoPath(raw)
		if normalizeErr != nil {
			report := domain.NewErrorReport(domain.ErrorKindMalformedOutput, "repository path failed validation")
			return report, normalizeErr
		}
		if !IsSchemaPath(normalized) {
			continue
		}
		if _, ok := seen[normalized]; ok {
			continue
		}
		if len(paths) >= e.maxPaths {
			truncated = true
			continue
		}
		seen[normalized] = struct{}{}
		paths = append(paths, normalized)
	}

	if len(paths) == 0 {
		return domain.NewSkippedReport(), nil
	}
	sort.Strings(paths)
	return domain.NewRunRequiredReport(paths, truncated), nil
}

func errorReport(err error) domain.GateReport {
	var sourceErr *source.Error
	if errors.As(err, &sourceErr) {
		return domain.NewErrorReport(sourceErr.Kind, sourceErr.Error())
	}
	if errors.Is(err, context.Canceled) {
		return domain.NewCancelledReport()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return domain.NewErrorReport(domain.ErrorKindTimeout, "evaluation deadline exceeded")
	}
	return domain.NewErrorReport(domain.ErrorKindCommandFailed, "repository read failed")
}
