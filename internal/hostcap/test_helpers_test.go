package hostcap

import (
	"context"
	"io"

	"github.com/klarkxy/doro/internal/secrets"
)

func newRedactingStreamWriter(stream string, maxBytes int, scrubber *secrets.SecretScrubber, emit func(stream, chunk string)) *redactingStreamWriter {
	return newLiveRedactingStreamWriter(stream, maxBytes, newLiveSecretScrubber(scrubber), emit)
}

func readResult(path, content string, coverage readCoverage) any {
	return readResultWithVersion(path, content, "", coverage)
}

func readBoundedCoverage(ctx context.Context, r io.Reader, maxBytes int, scrubber *secrets.SecretScrubber, sizeHint int64) (string, readCoverage, error) {
	return readBoundedCoverageLive(ctx, r, maxBytes, newLiveSecretScrubber(scrubber), sizeHint)
}

func readRangeCoverage(ctx context.Context, r io.Reader, startLine, endLine, maxBytes int, numbered bool, scrubber *secrets.SecretScrubber, sizeHint int64) (string, readCoverage, error) {
	return readRangeCoverageLive(ctx, r, startLine, endLine, maxBytes, numbered, newLiveSecretScrubber(scrubber), sizeHint)
}
