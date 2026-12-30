package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skrashevich/quasar-bridge-plugins/plugins/as09a/speech"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

func TestTranscription(t *testing.T) {
	pcm := bytes.Repeat([]byte{32, 1}, 48000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/audio/transcriptions" || r.Header.Get("Authorization") != "Bearer test" || r.FormValue("language") != "ru" || r.FormValue("model") != "asr" || r.FormValue("response_format") != "json" {
			t.Error("unexpected request")
			w.WriteHeader(400)
			return
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			return
		}
		defer file.Close()
		audio, _ := io.ReadAll(file)
		if header.Filename != "speech.wav" || !bytes.Equal(audio, append(speech.WAVHeader(len(pcm)), pcm...)) {
			t.Error("wrong audio")
		}
		fmt.Fprint(w, `{"text":"поздоровайся со мной"}`)
	}))
	defer server.Close()
	g, err := newGateway("", server.URL+"/v1/audio/transcriptions", "asr", "test")
	if err != nil {
		t.Fatal(err)
	}
	text, err := g.recognize(t.Context(), pcm)
	if err != nil || text != "поздоровайся со мной" {
		t.Fatal(text, err)
	}
	for _, u := range []string{"http://example.org/asr", "https://name:password@host/", "http://127.0.0.1/asr?key=test", "file:///tmp/x", "invalid"} {
		if _, err := newGateway("", u, "asr", "test"); err == nil {
			t.Error("accepted", u)
		}
	}
}

func TestGateway(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	srv := grpc.NewServer()
	speech.RegisterRecognizerServer(srv, gateway{recognize: func(ctx context.Context, data []byte) (string, error) {
		calls.Add(1)
		if !bytes.Equal(data, []byte{1, 2}) {
			t.Error("wrong PCM")
		}
		return "ready", nil
	}})
	go srv.Serve(ln)
	defer srv.Stop()
	conn, err := grpc.NewClient("passthrough:///"+ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, tc := range []string{"gap", "ok"} {
		t.Run(tc, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			s, err := speech.NewRecognizerClient(conn).Speech(ctx)
			if err != nil {
				t.Fatal(err)
			}
			send := func(req *speech.SpeechRequest) {
				t.Helper()
				if err := s.Send(req); err != nil {
					t.Fatal(err)
				}
			}
			recv := func() *speech.SpeechResponse {
				t.Helper()
				res, err := s.Recv()
				if err != nil {
					t.Fatal(err)
				}
				return res
			}
			send(&speech.SpeechRequest{Payload: &speech.SpeechRequest_Init{Init: &speech.Empty{}}})
			if recv().GetInit().GetPhraseId() == "" {
				t.Fatal("missing id")
			}
			chunk := &speech.SpeechRequestChunk{Data: []byte{1, 2}}
			if tc == "gap" {
				chunk.ChunkNum = 2
			}
			send(&speech.SpeechRequest{Payload: &speech.SpeechRequest_Chunk{Chunk: chunk}})
			if tc == "gap" {
				_, err := s.Recv()
				if status.Code(err) != codes.InvalidArgument || calls.Load() != 0 {
					t.Fatal("gap not rejected", err)
				}
				return
			}
			send(&speech.SpeechRequest{Payload: &speech.SpeechRequest_Eos{Eos: &speech.Empty{}}})
			if recv().GetTextSoFar().GetText() != "ready" || recv().GetEos() == nil {
				t.Fatal("missing final")
			}
			send(&speech.SpeechRequest{Payload: &speech.SpeechRequest_Abort{Abort: &speech.SpeechRequestAbort{Reason: "recognition_only"}}})
			if err := s.CloseSend(); err != nil {
				t.Fatal(err)
			}
			if recv().GetFinish().GetAbort().GetReason() != "recognition_only" {
				t.Fatal("missing acknowledgement")
			}
			if _, err := s.Recv(); err != io.EOF || calls.Load() != 1 {
				t.Fatal("not completed exactly once")
			}
		})
	}
}
