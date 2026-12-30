package proxy

import (
	"testing"

	"sx/internal/metrics"
)

func TestSourceLabelAndLowResultsProviderVocabulary(t *testing.T) {
	for _, engine := range []string{"firecrawl", "jina", "linkup"} {
		if got := sourceLabel(engine); got != engine {
			t.Errorf("sourceLabel(%q)=%q", engine, got)
		}
		found := false
		for _, known := range metrics.LowResultsEngines {
			if known == engine {
				found = true
			}
		}
		if !found {
			t.Errorf("LowResultsEngines missing %q", engine)
		}
	}
	if got := sourceLabel("unknown"); got != "other" {
		t.Errorf("sourceLabel(unknown)=%q", got)
	}
}
