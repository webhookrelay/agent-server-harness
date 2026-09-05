package llm

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func png(size int) Attachment {
	return Attachment{MediaType: "image/png", Data: make([]byte, size), Name: "shot.png"}
}

func TestAttachmentsAreRejectedRatherThanSilentlyDropped(t *testing.T) {
	require.NoError(t, ValidateAttachments(RoleUser, []Attachment{png(64)}))
	require.NoError(t, ValidateAttachments(RoleAssistant, nil))

	// An attachment the model never sees is worse than a refusal: the agent
	// answers confidently about an image it did not receive.
	require.ErrorIs(t, ValidateAttachments(RoleAssistant, []Attachment{png(64)}), ErrAttachmentRole)

	tooMany := make([]Attachment, MaxAttachments+1)
	for i := range tooMany {
		tooMany[i] = png(64)
	}
	require.ErrorContains(t, ValidateAttachments(RoleUser, tooMany), "the maximum is")

	require.ErrorContains(t,
		ValidateAttachments(RoleUser, []Attachment{png(MaxAttachmentBytes + 1)}), "bytes; the maximum is")
	require.ErrorContains(t,
		ValidateAttachments(RoleUser, []Attachment{{MediaType: "image/png"}}), "is empty")

	err := ValidateAttachments(RoleUser, []Attachment{{MediaType: "application/pdf", Data: []byte("x")}})
	require.ErrorContains(t, err, "application/pdf")
	// The error names what would work, so a host can fix it without reading us.
	require.True(t, strings.Contains(err.Error(), "image/png"))
}

// The two providers disagree about InputTokens. OpenAI-style servers report
// prompt_tokens as the whole prompt with cached_tokens a subset of it;
// Anthropic reports input_tokens as the part that was not served from cache.
// Adding the fields is right for one and double-counts for the other, and
// getting it wrong reported a session running at 96% as 49%.
func TestCacheAccountingHandlesBothProviderConventions(t *testing.T) {
	// vLLM / OpenAI: 70,800 prompt tokens of which 68,000 were cached.
	openai := Usage{InputTokens: 70_800, CacheRead: 68_000, OutputTokens: 283}
	require.Equal(t, 70_800, openai.PromptTokens())
	require.InDelta(t, 0.96, openai.CacheHitRate(), 0.01)

	// Anthropic: 2,800 fresh tokens plus 68,000 read from cache — the same
	// prompt, reported the other way, must produce the same answer.
	anthropic := Usage{InputTokens: 2_800, CacheRead: 68_000, OutputTokens: 283}
	require.Equal(t, 70_800, anthropic.PromptTokens())
	require.InDelta(t, 0.96, anthropic.CacheHitRate(), 0.01)

	require.Zero(t, Usage{}.CacheHitRate(), "no reads is zero, not a division by zero")
	require.Zero(t, Usage{InputTokens: 500}.CacheHitRate())
	require.Equal(t, 500, Usage{InputTokens: 500}.PromptTokens())
}

// Effective accounting discounts cache reads 10x so a budget meters cost, not
// context volume — and it must land on the same answer under both provider
// conventions, exactly like PromptTotal.
func TestEffectivePromptTotalDiscountsCacheReads(t *testing.T) {
	// 70,800-token prompt, 68,000 served from cache: 2,800 fresh + 6,800.
	require.Equal(t, 9_600, EffectivePromptTotal(70_800, 68_000, 0), "openai convention")
	require.Equal(t, 9_600, EffectivePromptTotal(2_800, 68_000, 0), "anthropic convention")
	// No cache involvement: effective equals the raw prompt.
	require.Equal(t, 500, EffectivePromptTotal(500, 0, 0))
	// Cache writes are not discounted; they cost more than fresh input, not less.
	require.Equal(t, 70_800, EffectivePromptTotal(2_800, 0, 68_000))
}
