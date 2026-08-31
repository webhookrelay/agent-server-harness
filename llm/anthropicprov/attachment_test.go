package anthropicprov

import (
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/webhookrelay/agent-server-harness/llm"
)

func TestUserAttachmentsBecomeBase64ImageBlocksBeforeTheText(t *testing.T) {
	data := []byte{0x89, 0x50, 0x4e, 0x47}
	out, err := toAnthropicMessages([]llm.Message{{
		Role: llm.RoleUser, Text: "what failed here?",
		Attachments: []llm.Attachment{{MediaType: "image/png", Data: data, Name: "shot.png"}},
	}})
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.Len(t, out[0].Content, 2)

	image := out[0].Content[0].OfImage
	require.NotNil(t, image, "images come first, so the model reads the question last")
	require.Equal(t, base64.StdEncoding.EncodeToString(data), image.Source.OfBase64.Data)
	require.Equal(t, "image/png", string(image.Source.OfBase64.MediaType))

	require.NotNil(t, out[0].Content[1].OfText)
	require.Equal(t, "what failed here?", out[0].Content[1].OfText.Text)
}

func TestAnUnsendableAttachmentFailsConversion(t *testing.T) {
	_, err := toAnthropicMessages([]llm.Message{{
		Role: llm.RoleUser, Text: "look",
		Attachments: []llm.Attachment{{MediaType: "text/csv", Data: []byte("a,b")}},
	}})
	require.ErrorContains(t, err, "text/csv")

	// An attachment on an assistant message is a host bug, and replaying the
	// provider's own Opaque blocks must not paper over it.
	_, err = toAnthropicMessages([]llm.Message{{
		Role: llm.RoleAssistant, Text: "here",
		Attachments: []llm.Attachment{{MediaType: "image/png", Data: []byte{1}}},
	}})
	require.ErrorIs(t, err, llm.ErrAttachmentRole)
}
