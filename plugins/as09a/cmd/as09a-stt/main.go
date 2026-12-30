// as09a-stt runs on the operator's recognition host, outside Bridge.
// It has no access to the speaker session, assistant skills or native commands.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"io"
	"log"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/skrashevich/quasar-bridge-plugins/plugins/as09a/speech"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type gateway struct {
	speech.UnimplementedRecognizerServer
	recognize func(context.Context, []byte) (string, error)
}

func (g gateway) Speech(s grpc.BidiStreamingServer[speech.SpeechRequest, speech.SpeechResponse]) error {
	invalid := status.Error(codes.InvalidArgument, "invalid request sequence")
	first, err := s.Recv()
	if err != nil || first.GetInit() == nil {
		return invalid
	}
	init := &speech.SpeechResponseInit{PhraseId: rand.Text()}
	if err := s.Send(&speech.SpeechResponse{Payload: &speech.SpeechResponse_Init{Init: init}}); err != nil {
		return err
	}
	var pcm []byte
	for seq := int32(0); ; seq++ {
		req, err := s.Recv()
		if err != nil {
			return invalid
		}
		if req.GetEos() != nil && len(pcm) > 0 {
			break
		}
		part := req.GetChunk()
		if part == nil || part.ChunkNum != seq || seq >= 256 || len(part.Data) == 0 || len(part.Data)%2 != 0 || len(pcm)+len(part.Data) > speech.MaxPCM {
			return invalid
		}
		pcm = append(pcm, part.Data...)
	}
	ctx, cancel := context.WithTimeout(s.Context(), 7*time.Second)
	defer cancel()
	text, err := g.recognize(ctx, pcm)
	if err != nil || ctx.Err() != nil {
		return status.Error(codes.Unavailable, "ASR unavailable")
	}
	hypothesis := &speech.SpeechResponseTextSoFar{Text: text}
	if err := s.Send(&speech.SpeechResponse{Payload: &speech.SpeechResponse_TextSoFar{TextSoFar: hypothesis}}); err != nil {
		return err
	}
	if err := s.Send(&speech.SpeechResponse{Payload: &speech.SpeechResponse_Eos{Eos: &speech.Empty{}}}); err != nil {
		return err
	}
	req, err := s.Recv()
	if err != nil || req.GetAbort().GetReason() != "recognition_only" {
		return invalid
	}
	if _, err = s.Recv(); err != io.EOF {
		return invalid
	}
	finish := &speech.SpeechResponseFinish{Continuation: &speech.SpeechResponseFinish_Abort{Abort: req.GetAbort()}}
	if err := s.Send(&speech.SpeechResponse{Payload: &speech.SpeechResponse_Finish{Finish: finish}}); err != nil {
		return err
	}
	log.Print("ASR complete, abort confirmed")
	return nil
}

// OpenAI-compatible audio/transcriptions endpoint. Credentials stay on this host.
func transcription(ctx context.Context, endpoint, model, key string, pcm []byte) (string, error) {
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	_ = writer.WriteField("model", model)
	_ = writer.WriteField("language", "ru")
	_ = writer.WriteField("response_format", "json")
	file, err := writer.CreateFormFile("file", "speech.wav")
	if err != nil {
		return "", speech.ErrRecognition
	}
	_, _ = file.Write(speech.WAVHeader(len(pcm)))
	_, _ = file.Write(pcm)
	if err := writer.Close(); err != nil {
		return "", speech.ErrRecognition
	}
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, &buf)
	if err != nil {
		return "", speech.ErrRecognition
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	return speech.Transcribe(req)
}

func newGateway(asr, external, model, key string) (gateway, error) {
	var g gateway
	endpoint := asr
	if external != "" {
		endpoint = external
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || (u.Scheme != "https" && !(u.Scheme == "http" && u.Hostname() == "127.0.0.1")) {
		return g, errors.New("use HTTPS or HTTP on 127.0.0.1, without embedded credentials, query or fragment")
	}
	if external != "" {
		if model == "" {
			return g, errors.New("missing -model")
		}
		g.recognize = func(ctx context.Context, pcm []byte) (string, error) {
			return transcription(ctx, external, model, key, pcm)
		}
	} else {
		g.recognize = func(ctx context.Context, pcm []byte) (string, error) { return speech.ASR(ctx, asr, pcm) }
	}
	return g, nil
}

func main() {
	asr := flag.String("asr", "http://127.0.0.1:8082/asr", "standalone Capsula ASR URL")
	external := flag.String("transcriptions", "", "OpenAI-compatible transcription URL instead of Capsula ASR")
	model := flag.String("model", "whisper-1", "transcription model")
	flag.Parse()
	g, err := newGateway(*asr, *external, *model, os.Getenv("STT_API_KEY"))
	if err != nil {
		log.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:18082")
	if err != nil {
		log.Fatal(err)
	}
	server := grpc.NewServer(grpc.MaxRecvMsgSize(32768), grpc.MaxConcurrentStreams(4))
	speech.RegisterRecognizerServer(server, g)
	log.Print("ASR gateway listening on 127.0.0.1:18082")
	log.Fatal(server.Serve(listener))
}
