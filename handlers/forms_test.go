package handlers_test

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"testing"

	"github.com/nyaruka/courier/v26/handlers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecodeAndValidateFormMultipart(t *testing.T) {
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	writer.WriteField("from", "+250788383383")
	part, _ := writer.CreateFormFile("media", "big.bin")
	part.Write(bytes.Repeat([]byte("x"), 2*1024*1024)) // over the in-memory limit so it's spooled to disk
	writer.Close()

	r, _ := http.NewRequest(http.MethodPost, "http://example.com/receive", body)
	r.Header.Set("Content-Type", writer.FormDataContentType())

	form := &struct {
		From string `name:"from" validate:"required"`
	}{}
	require.NoError(t, handlers.DecodeAndValidateForm(form, r))
	assert.Equal(t, "+250788383383", form.From)

	// the temp file the upload was spooled to has been removed
	_, err := r.MultipartForm.File["media"][0].Open()
	assert.Error(t, err)
}
