package main

import (
	"context"
	"io"
	"strings"

	"github.com/skrashevich/quasar-bridge-plugins/plugins/as09a/speech"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type recognizer func(context.Context, []byte) (string, error)

// Capture profiles keep the legacy auto/xiaomi choices and never switch
// existing installations to network recognition without operator opt-in.
func captureProfile(profile string) (bool, recognizer, int, error) {
	xiaomi := profile == "xiaomi" || strings.HasPrefix(profile, "xiaomi-")
	switch profile {
	case "", "auto", "xiaomi":
		return xiaomi, nil, 0, nil
	case "grpc", "xiaomi-grpc":
		return xiaomi, func(ctx context.Context, pcm []byte) (string, error) {
			return recognizeGRPC(ctx, "127.0.0.1:18082", pcm)
		}, 18082, nil
	case "asr-http", "xiaomi-asr-http":
		return xiaomi, func(ctx context.Context, pcm []byte) (string, error) {
			return speech.ASR(ctx, "http://127.0.0.1:8082/asr", pcm)
		}, 8082, nil
	default:
		return false, nil, 0, speech.ErrRecognition
	}
}

// The gRPC endpoint is always a loopback listener or tunnel. Never use
// voice-agent credentials for ASR. One cancellable stream per utterance.
func recognizeGRPC(ctx context.Context, addr string, pcm []byte) (string, error) {
	if len(pcm) == 0 || len(pcm) > maxInput || len(pcm)%2 != 0 {
		return "", speech.ErrRecognition
	}
	conn, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithNoProxy(), grpc.WithDisableRetry(), grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(32768)))
	if err != nil {
		return "", speech.ErrRecognition
	}
	defer conn.Close()
	s, err := speech.NewRecognizerClient(conn).Speech(ctx)
	if err != nil || s.Send(&speech.SpeechRequest{Payload: &speech.SpeechRequest_Init{Init: &speech.Empty{}}}) != nil {
		return "", speech.ErrRecognition
	}
	hello, err := s.Recv()
	if err != nil || hello.GetInit().GetPhraseId() == "" {
		return "", speech.ErrRecognition
	}
	for seq := int32(0); len(pcm) > 0; seq++ {
		n := min(len(pcm), 16000)
		chunk := &speech.SpeechRequestChunk{ChunkNum: seq, Data: pcm[:n]}
		if s.Send(&speech.SpeechRequest{Payload: &speech.SpeechRequest_Chunk{Chunk: chunk}}) != nil {
			return "", speech.ErrRecognition
		}
		pcm = pcm[n:]
	}
	if s.Send(&speech.SpeechRequest{Payload: &speech.SpeechRequest_Eos{Eos: &speech.Empty{}}}) != nil {
		return "", speech.ErrRecognition
	}
	// Never route a partial. An empty revision invalidates the previous text.
	var text string
	for range 256 {
		res, err := s.Recv()
		if err != nil {
			return "", speech.ErrRecognition
		}
		switch {
		case res.GetStatus() != nil, res.GetKeywordConfirmed() != nil:
		case res.GetTextSoFar() != nil:
			text = res.GetTextSoFar().Text
		case res.GetEos() != nil:
			const reason = "recognition_only"
			abort := &speech.SpeechRequestAbort{Reason: reason}
			if s.Send(&speech.SpeechRequest{Payload: &speech.SpeechRequest_Abort{Abort: abort}}) != nil || s.CloseSend() != nil {
				return "", speech.ErrRecognition
			}
			ack, err := s.Recv()
			if err != nil || ack.GetFinish().GetAbort().GetReason() != reason {
				return "", speech.ErrRecognition
			}
			if _, err = s.Recv(); err != io.EOF {
				return "", speech.ErrRecognition
			}
			return speech.Text(text)
		default:
			return "", speech.ErrRecognition
		}
	}
	return "", speech.ErrRecognition
}
