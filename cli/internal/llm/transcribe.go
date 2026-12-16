package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
)

// Transcribe sends only the audio and its format. The original filename and the
// message it came with stay on the server. Never replay the upload on a redirect.
func (c *Client) Transcribe(ctx context.Context, data []byte, mimeType string) (string, error) {
	ext := map[string]string{
		"audio/mp4": "m4a", "audio/mpeg": "mp3", "audio/wav": "wav",
		"audio/ogg": "ogg", "audio/webm": "webm",
	}[mimeType]
	if ext == "" || len(data) == 0 {
		return "", errors.New("unsupported audio")
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("model", "gpt-transcribe"); err != nil {
		return "", err
	}
	part, err := form.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="file"; filename="voice.` + ext + `"`},
		"Content-Type":        {mimeType},
	})
	if err != nil {
		return "", err
	}
	if _, err := part.Write(data); err != nil {
		return "", err
	}
	if err := form.Close(); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("audio/transcriptions"), &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	req.Header.Set("Content-Type", form.FormDataContentType())
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	client := *hc
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	// Do not return a provider's error payload or a partial transcript.
	const maxResponse = 64 << 10
	var result struct {
		Text string `json:"text"`
	}
	if resp.StatusCode != http.StatusOK {
		return "", errors.New("transcription refused")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(raw) > maxResponse || json.Unmarshal(raw, &result) != nil || strings.TrimSpace(result.Text) == "" {
		return "", errors.New("invalid transcription")
	}
	return result.Text, nil
}
