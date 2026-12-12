package jmap

import (
	"mime"
	"net/http"
	"strings"

	"github.com/jhillyerd/enmime/v2"
	"github.com/ziembor/mailpit/internal/storage"
)

// The blob ID of a message is its ID, and that of a part is the message ID and the part ID. Message
// IDs never contain an underscore, and the dots of a part ID are not allowed in a JMAP ID.
const partSeparator = "__"

func partBlobID(messageID, partID string) string {
	return messageID + partSeparator + strings.ReplaceAll(partID, ".", "_")
}

// blob returns an upload, a message or a part of one
func blob(blobID string) ([]byte, bool) {
	messageID, partID, isPart := strings.Cut(blobID, partSeparator)

	if i, ok := memory.get(messageID); ok {
		if !isPart {
			return i.data, true
		}
		if i.env == nil {
			return nil, false
		}

		return partContent(i.env, partID)
	}

	if !isPart {
		raw, err := storage.GetMessageRaw(messageID)

		return raw, err == nil
	}

	env, _, err := storage.GetEnvelope(messageID)
	if err != nil {
		return nil, false
	}

	return partContent(env, partID)
}

func partContent(env *enmime.Envelope, partID string) ([]byte, bool) {
	part := findPart(env.Root, strings.ReplaceAll(partID, "_", "."))
	if part == nil {
		return nil, false
	}

	return part.Content, true
}

func findPart(p *enmime.Part, partID string) *enmime.Part {
	if p == nil {
		return nil
	}
	if p.PartID == partID && !isMultipart(p) {
		return p
	}
	for _, c := range children(p) {
		if found := findPart(c, partID); found != nil {
			return found
		}
	}

	return nil
}

// DownloadHandler returns a message or part (RFC 8620 section 6.2). The request path values are
// accountId, blobId and name.
func DownloadHandler(w http.ResponseWriter, r *http.Request) {
	if r.PathValue("accountId") != accountID {
		http.NotFound(w, r)
		return
	}

	data, ok := blob(r.PathValue("blobId"))
	if !ok {
		http.NotFound(w, r)
		return
	}

	contentType := "application/octet-stream"
	if mediaType, params, err := mime.ParseMediaType(r.URL.Query().Get("type")); err == nil {
		if formatted := mime.FormatMediaType(mediaType, params); formatted != "" {
			contentType = formatted
		}
	}

	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": r.PathValue("name")})
	if disposition == "" {
		disposition = "attachment"
	}

	// the type and content are those of whoever sent the message, and this is the same origin as
	// the web UI, so a browser is told to save it and never to display it
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", disposition)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Cache-Control", "private, immutable, max-age=86400")

	_, _ = w.Write(data) // #nosec G705 -- never displayed, because of the headers above
}
