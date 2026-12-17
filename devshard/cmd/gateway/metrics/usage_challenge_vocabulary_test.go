package metrics

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/types"
	"devshard/user"
)

func TestUsageChallengePollRecognizesEveryUserDetail(t *testing.T) {
	path := filepath.Join("..", "..", "..", "user", "vocabulary.go")
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	require.NoError(t, err)
	count := 0
	for _, decl := range file.Decls {
		block, ok := decl.(*ast.GenDecl)
		if !ok || block.Tok != token.CONST {
			continue
		}
		for _, spec := range block.Specs {
			value := spec.(*ast.ValueSpec)
			for i, name := range value.Names {
				if !strings.HasPrefix(name.Name, "UsageChallengeDetail") {
					continue
				}
				count++
				require.Greater(t, len(value.Values), i, name.Name)
				literal, ok := value.Values[i].(*ast.BasicLit)
				require.True(t, ok, name.Name)
				detail, err := strconv.Unquote(literal.Value)
				require.NoError(t, err, name.Name)
				require.True(t, user.IsUsageChallengeDetail(detail), name.Name)
				require.Equal(t, detail, usageChallengePollOutcomeLabel(user.UsageChallengeRefused, 0, detail), name.Name)
			}
		}
	}
	require.Positive(t, count)
}

func TestUsageChallengePollLabelsVotesAndScheduleDetails(t *testing.T) {
	const valid = types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID
	require.Equal(t, "valid", usageChallengePollOutcomeLabel(user.UsageChallengeAnswered, valid, "schedule_unavailable"))
	require.Equal(t, "schedule_unavailable", usageChallengePollOutcomeLabel(user.UsageChallengeRefused, valid, "schedule_unavailable"))
	for _, detail := range []string{"session_closed", "gateway_stopped", "panic"} {
		require.Equal(t, detail, usageChallengePollOutcomeLabel(user.UsageChallengeFinished, 0, detail))
	}
	require.Equal(t, "other", usageChallengePollOutcomeLabel(user.UsageChallengeFinished, 0, "unbounded detail"))
}
