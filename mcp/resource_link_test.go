package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A resource link's description and mimeType are optional in the schema: a
// link without them leaves both out rather than sending them empty, and one
// with them sends both. The mimeType of image and audio content is required,
// and is sent even when empty.
func TestResourceLinkLeavesOutAnUnsetDescriptionAndMIMEType(t *testing.T) {
	bare, err := json.Marshal(ResourceLink{Type: ContentTypeLink, URI: "file:///a", Name: "a"})
	require.NoError(t, err)
	assert.JSONEq(t, `{"type":"resource_link","uri":"file:///a","name":"a"}`, string(bare))

	full, err := json.Marshal(NewResourceLink("file:///a", "a", "the a file", "text/plain"))
	require.NoError(t, err)
	assert.JSONEq(t, `{"type":"resource_link","uri":"file:///a","name":"a","description":"the a file","mimeType":"text/plain"}`, string(full))

	image, err := json.Marshal(ImageContent{Type: ContentTypeImage, Data: "AA=="})
	require.NoError(t, err)
	assert.Contains(t, string(image), `"mimeType":""`, "image content's mimeType is required")
	audio, err := json.Marshal(AudioContent{Type: ContentTypeAudio, Data: "AA=="})
	require.NoError(t, err)
	assert.Contains(t, string(audio), `"mimeType":""`, "audio content's mimeType is required")
}
