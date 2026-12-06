package mediaworker

import (
	"fmt"

	"github.com/rarebit-one/heyarr-core/internal/domain/identification"
)

// selectComicIssueArtifact requires one unambiguous comic file whose own name
// identifies the requested issue. A release name is not evidence about its
// payload. This also rechecks candidates selected before the search gate.
func selectComicIssueArtifact(batch verifiedTransfer, target identification.ComicIssueTarget) (verifiedTransfer, error) {
	matcher, err := identification.NewComicIssueMatcher(target)
	if err != nil {
		return verifiedTransfer{}, err
	}
	var matches []artifact
	for _, a := range batch.artifacts {
		if matcher.MatchesFile(a.Path) {
			matches = append(matches, a)
		}
	}
	if len(matches) != 1 {
		return verifiedTransfer{}, fmt.Errorf("comic issue verification found %d matching files; exactly one is required", len(matches))
	}
	batch.artifacts = matches
	batch.pack = false
	return batch, nil
}
