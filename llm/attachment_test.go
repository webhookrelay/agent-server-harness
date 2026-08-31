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
