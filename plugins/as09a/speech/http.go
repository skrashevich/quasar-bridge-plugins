package speech

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"
)

var ErrRecognition = errors.New("recognition failed")

const MaxPCM = 30 * 32000

func Text(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 16000 || strings.ContainsRune(s, 0) || !utf8.ValidString(s) {
		return "", ErrRecognition
	}
	return s, nil
}

// The standalone Capsula ASR service reads a sequence of WAVs and inspects
// only 64 KiB per RIFF. Keep every individual WAV shorter than that.
func ASR(ctx context.Context, endpoint string, pcm []byte) (string, error) {
	if len(pcm) == 0 || len(pcm) > MaxPCM || len(pcm)%2 != 0 {
		return "", ErrRecognition
	}
	var body bytes.Buffer
	for len(pcm) > 0 {
		n := min(len(pcm), 32000)
		body.Write(WAVHeader(n))
		body.Write(pcm[:n])
		pcm = pcm[n:]
	}
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, &body)
	if err != nil {
		return "", ErrRecognition
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	return Transcribe(req)
}

// Use one request. Don't follow redirects, forward device headers, inherit
// environment proxies, or include URLs, tokens or transcripts in errors.
func Transcribe(req *http.Request) (string, error) {
	tr := &http.Transport{DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 16384}
	res, err := tr.RoundTrip(req)
	if err != nil {
		return "", ErrRecognition
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", ErrRecognition
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 65537))
	var out struct {
		Text  string `json:"text"`
		Error any    `json:"error"`
	}
	if err != nil || len(data) > 65536 || json.Unmarshal(data, &out) != nil || out.Error != nil {
		return "", ErrRecognition
	}
	return Text(out.Text)
}

func WAVHeader(n int) []byte {
	b := []byte("RIFF....WAVEfmt ....................data....")
	le := binary.LittleEndian
	le.PutUint32(b[4:], uint32(n+36))
	le.PutUint32(b[16:], 16)
	le.PutUint16(b[20:], 1)
	le.PutUint16(b[22:], 1)
	le.PutUint32(b[24:], 16000)
	le.PutUint32(b[28:], 32000)
	le.PutUint16(b[32:], 2)
	le.PutUint16(b[34:], 16)
	le.PutUint32(b[40:], uint32(n))
	return b
}
