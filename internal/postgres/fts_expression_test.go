package postgres

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestPGFTSExpressionInputErrors(t *testing.T) {
	for _, query := range []string{`"a" OR`, `"a" ("b")`, `"reader" OR broken"`, `"reader" OR ""`} {
		t.Run(query, func(t *testing.T) {
			var pb paramBuilder
			_, err := pgFTSExpression(query, "m.content", &pb)
			var inputErr *db.SearchInputError
			require.ErrorAs(t, err, &inputErr)
		})
	}
}

func TestPGFTSExpressionUsesBigmLikeForCJKAndShortTerms(t *testing.T) {
	var pb paramBuilder
	sqlStr, err := pgFTSExpression(`"飞牛" AND "Workspace"`, "COALESCE(m.dialogue_text, m.content)", &pb)
	require.NoError(t, err)
	assert.Contains(t, sqlStr, `COALESCE(m.dialogue_text, m.content) LIKE $1 ESCAPE E'\\'`)
	assert.Contains(t, sqlStr, `COALESCE(m.dialogue_text, m.content) ILIKE $2 ESCAPE E'\\'`)
	assert.Equal(t, []any{"%飞牛%", "%Workspace%"}, pb.args)
}
