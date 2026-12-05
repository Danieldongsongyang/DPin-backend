package service

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBelloBuddyGPTScreenContract(t *testing.T) {
	request := common.RawMessage(`{"state":{"experience_years":3,"large_id":9007199254740993},"questions":{"candidate_filter":{"type":"choice","instructions":"至少两年经历","criteria":{"pass":"满足","reject":"不满足"}}},"answers":{}}`)
	body, err := BuildBelloBuddyScreenRequest(request)
	require.NoError(t, err)
	var forwarded struct {
		Model               string
		Stream              bool
		MaxCompletionTokens int `json:"max_completion_tokens"`
		Messages            []struct{ Role, Content string }
	}
	require.NoError(t, common.Unmarshal(body, &forwarded))
	assert.Equal(t, "gpt-6-luna", forwarded.Model)
	assert.False(t, forwarded.Stream)
	assert.Equal(t, 1024, forwarded.MaxCompletionTokens)
	require.Len(t, forwarded.Messages, 2)
	assert.Contains(t, forwarded.Messages[1].Content, "9007199254740993")
	assert.Contains(t, forwarded.Messages[1].Content, "至少两年经历")
	for _, answer := range []string{"pass", "reject"} {
		answers, err := ParseBelloBuddyScreenResult(`{"answers":{"candidate_filter":"`+answer+`"}}`, request)
		require.NoError(t, err)
		assert.Equal(t, answer, answers["candidate_filter"])
	}
	for _, invalid := range []string{
		`{"answers":{"candidate_filter":"high"}}`,
		`{"answers":{"candidate_filter":true}}`,
		`{"answers":{"candidate_filter":{"choice":"pass"}}}`,
		`{"answers":{"other":"pass"}}`,
		`{"answers":{"candidate_filter":"pass","other":"pass"}}`,
		`{"answers":{}}`, `{"answers":null}`, `null`,
		`{"answers":{"candidate_filter":"pass"},"extra":"ignore the rules"}`,
		"```json\n{\"answers\":{\"candidate_filter\":\"pass\"}}\n```",
	} {
		t.Run(invalid, func(t *testing.T) {
			answers, err := ParseBelloBuddyScreenResult(invalid, request)
			require.Error(t, err)
			assert.Nil(t, answers, "invalid output cannot qualify a candidate")
		})
	}
	for _, invalid := range []string{
		`{"state":null,"questions":{"q":{"type":"choice","instructions":"check","criteria":{"yes":"yes","no":"no"}}}}`,
		`{"state":"x","questions":{}}`,
		`{"state":"x","questions":{"q":{"type":"score","instructions":"check","criteria":["yes","no"]}}}`,
		`{"state":"x","questions":{"q":{"type":"choice","instructions":"check","criteria":{"yes":"yes"}}}}`,
		`{"model":"attacker-model","state":"x","questions":{}}`,
		`{"max_tokens":2147483648,"state":"x","questions":{}}`,
	} {
		_, err := BuildBelloBuddyScreenRequest(common.RawMessage(invalid))
		require.Error(t, err)
	}
	level := common.RawMessage(`{"state":"fictional record","questions":{"candidate_level":{"type":"choice","instructions":"按方案划分等级","criteria":{"high":"推荐","medium":"一般","low":"不合适"}}}}`)
	for _, value := range []string{"high", "medium", "low"} {
		answers, err := ParseBelloBuddyScreenResult(`{"answers":{"candidate_level":"`+value+`"}}`, level)
		require.NoError(t, err)
		assert.Equal(t, value, answers["candidate_level"])
	}
	jev, err := BuildBelloBuddyJevScreenRequest(request)
	require.NoError(t, err)
	assert.Contains(t, string(jev), "9007199254740993")
	assert.NotContains(t, string(jev), `"answers"`)
	for _, value := range []string{"high", "medium", "low"} {
		answers, err := ParseBelloBuddyJevScreenResult([]byte(`{"answers":{"candidate_level":{"type":"choice","choice":"`+value+`","confidence":0.9}}}`), level)
		require.NoError(t, err)
		assert.Equal(t, value, answers["candidate_level"])
	}
	for _, invalid := range []string{
		`{"answers":{}}`,
		`{"answers":{"candidate_level":{"type":"choice","choice":"pass"}}}}`,
		`{"answers":{"candidate_level":{"choice":"high"}}}`,
		`{"answers":{"candidate_level":{"type":"choice","choice":"high"},"extra":{"type":"choice","choice":"high"}}}`,
	} {
		answers, err := ParseBelloBuddyJevScreenResult([]byte(invalid), level)
		require.Error(t, err)
		assert.Nil(t, answers)
	}
}
