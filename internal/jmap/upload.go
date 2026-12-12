package jmap

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/ziembor/mailpit/internal/tools"
)

// how many bytes of uploads are read at the same time
var uploadBudget = tools.NewBudget(50 << 20)

// UploadHandler keeps a file in memory (RFC 8620 section 6.1). The request path value is accountId.
func UploadHandler(w http.ResponseWriter, r *http.Request) {
	if r.PathValue("accountId") != accountID {
		http.NotFound(w, r)
		return
	}

	limit := int64(UploadLimit())
	tooLarge := func() {
		problem(w, http.StatusRequestEntityTooLarge, "limit", "the file is too large", "maxSizeUpload")
	}

	n := r.ContentLength
	if n > limit {
		w.Header().Set("Connection", "close")
		tooLarge()
		return
	}
	if n < 0 {
		n = limit
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	release, err := uploadBudget.Acquire(ctx, n)
	if err != nil {
		problem(w, http.StatusServiceUnavailable, "limit", "too many uploads at once", "maxConcurrentUpload")
		return
	}
	defer release()

	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			tooLarge()
			return
		}
		http.Error(w, "the upload could not be read", http.StatusBadRequest)
		return
	}

	mediaType := "application/octet-stream"
	if t, params, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err == nil {
		if formatted := mime.FormatMediaType(t, params); formatted != "" {
			mediaType = formatted
		}
	}

	i := memory.add(uploadPrefix, item{data: data, mediaType: mediaType})

	writeJSON(w, http.StatusCreated, object{"accountId": accountID, "blobId": i.id, "type": mediaType, "size": len(data)})
}
