//go:build unit

package service

import (
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestParseGeminiListModelsQuery(t *testing.T) {
	q, err := ParseGeminiListModelsQuery("", "")
	require.NoError(t, err)
	require.Equal(t, GeminiListModelsQuery{}, q)

	q, err = ParseGeminiListModelsQuery("0", "")
	require.NoError(t, err)
	require.Equal(t, GeminiListModelsQuery{PageSize: 0}, q)

	q, err = ParseGeminiListModelsQuery("1000", "Chttb2RlbHMvZ2VtaW5p+abc/def==")
	require.NoError(t, err)
	require.Equal(t, GeminiListModelsQuery{PageSize: 1000, PageToken: "Chttb2RlbHMvZ2VtaW5p+abc/def=="}, q)

	q, err = ParseGeminiListModelsQuery("", strings.Repeat("a", maxGeminiListModelsPageTokenLen))
	require.NoError(t, err)
	require.Len(t, q.PageToken, maxGeminiListModelsPageTokenLen)

	for _, badSize := range []string{"-1", "abc", "1.5", "10\n", " 10"} {
		_, err = ParseGeminiListModelsQuery(badSize, "")
		require.Error(t, err, "pageSize=%q", badSize)
	}
	for _, badToken := range []string{
		"tok\r\n",
		"tok\x00",
		"tok\x7f",
		strings.Repeat("a", maxGeminiListModelsPageTokenLen+1),
	} {
		_, err = ParseGeminiListModelsQuery("", badToken)
		require.Error(t, err, "pageToken len=%d", len(badToken))
	}
}
