package openai

import (
	"bytes"
	"context"
	"fmt"
	"mime/multipart"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type transcriptionExecutor struct {
	websocketDirectCaptureExecutor
	payload []byte
}

func (e *transcriptionExecutor) Execute(_ context.Context, _ *coreauth.Auth, req coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	e.payload = req.Payload
	return coreexecutor.Response{Payload: []byte(`{"status":"completed","output":[{"type":"reasoning"},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Wie spät ist es?"}]}]}`)}, nil
}

func TestAudioTranscriptions(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	executor := &transcriptionExecutor{websocketDirectCaptureExecutor: websocketDirectCaptureExecutor{provider: "codex"}}
	manager.RegisterExecutor(executor)
	credential := &coreauth.Auth{ID: "transcription-test", Provider: "codex", Status: coreauth.StatusActive}
	if _, err := manager.Register(context.Background(), credential); err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(credential.ID, credential.Provider, []*registry.ModelInfo{{ID: transcriptionModel}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(credential.ID) })
	handler := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
	handler.RealtimeTranscription = func(c *gin.Context, pcm []byte, rate int, language string) {
		c.JSON(200, gin.H{"text": fmt.Sprintf("live %x %d %s", pcm, rate, language)})
	}
	router := gin.New()
	router.POST("/v1/audio/transcriptions", handler.AudioTranscriptions)
	const header = "RIFF\x26\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00data\x02\x00\x00\x00"
	for _, tc := range []struct {
		name, wav, model string
		status           int
		want             string
	}{
		{"speech", header + "\x01\x00", transcriptionModel, 200, "Wie spät ist es?"},
		{"silence", header + "\x00\x00", transcriptionModel, 200, ""},
		{"realtime", header + "\x01\x00", liveTranscriptionModel, 200, "live 0100 16000 de"},
		{"truncated", header + "\x00", transcriptionModel, 400, ""},
		{"wrong model", header + "\x01\x00", "whisper-1", 400, ""},
		{"size limit", strings.Repeat("x", transcriptionBodyLimit), transcriptionModel, 413, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor.payload = nil
			var buf bytes.Buffer
			writer := multipart.NewWriter(&buf)
			part, err := writer.CreateFormFile("file", "audio.wav")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = part.Write([]byte(tc.wav)); err != nil {
				t.Fatal(err)
			}
			for key, value := range map[string]string{"model": tc.model, "response_format": "json", "language": "de-DE"} {
				if err = writer.WriteField(key, value); err != nil {
					t.Fatal(err)
				}
			}
			if err = writer.Close(); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest("POST", "/v1/audio/transcriptions", &buf)
			req.Header.Set("Content-Type", writer.FormDataContentType())
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status %d: %s", rec.Code, rec.Body)
			}
			if tc.status != 200 {
				if executor.payload != nil {
					t.Fatal("invalid request reached model")
				}
				return
			}
			if got := ojson.GetBytes(rec.Body.Bytes(), "text"); !got.Exists() || got.String() != tc.want {
				t.Fatalf("unexpected transcript: %s", rec.Body)
			}
			if tc.model == liveTranscriptionModel {
				if executor.payload != nil {
					t.Fatal("realtime request reached the Responses pipeline")
				}
				return
			}
			if got := ojson.GetBytes(executor.payload, "input.0.content.0.audio_url").String(); got != "data:audio/wav;base64,"+base64.StdEncoding.EncodeToString([]byte(tc.wav)) {
				t.Fatal("WAV changed in transit")
			}
			if !strings.Contains(ojson.GetBytes(executor.payload, "instructions").String(), "language: de-DE.") {
				t.Fatal("language missing")
			}
		})
	}
}
