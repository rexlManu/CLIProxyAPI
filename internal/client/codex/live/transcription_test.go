package live

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestTranscribe(t *testing.T) {
	const completed = "conversation.item.input_audio_transcription.completed"
	for _, tc := range []struct {
		name          string
		pcm           []byte
		rate          int
		language      string
		event         gin.H
		status        int
		want          string
		upstreamBytes int
	}{
		{"speech", make([]byte, 320000), 16000, "de", gin.H{"type": completed, "transcript": " Wie spät ist es? "}, 200, "Wie spät ist es?", 480000},
		{"no speech", make([]byte, 48000), 24000, "", gin.H{"type": completed, "transcript": ""}, 200, "", 48000},
		{"shorter than the upstream minimum", make([]byte, 320), 16000, "", gin.H{"type": completed, "transcript": ""}, 200, "", minTranscriptionBytes},
		{"upstream error", make([]byte, 48000), 24000, "", gin.H{"type": "error", "error": gin.H{"message": "no"}}, 502, "", 48000},
		{"unsupported rate", make([]byte, 48000), 48000, "", nil, 400, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			received := 0
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("model") != defaultStandardRealtimeModel || r.Header.Get("Authorization") != "Bearer test-oauth" {
					t.Error("wrong model or auth")
				}
				var upgrader websocket.Upgrader
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer func() { _ = conn.Close() }()
				for {
					_, message, errRead := conn.ReadMessage()
					if errRead != nil {
						t.Error(errRead)
						return
					}
					switch ojson.GetBytes(message, "type").String() {
					case "session.update":
						input := ojson.GetBytes(message, "session.audio.input")
						if input.Get("transcription.model").String() != transcriptionModel || input.Get("format.rate").Int() != 24000 ||
							!input.Get("turn_detection").Exists() || input.Get("transcription.languages.0").String() != tc.language {
							t.Errorf("unexpected session: %s", message)
						}
					case "input_audio_buffer.append":
						audio, errDecode := base64.StdEncoding.DecodeString(ojson.GetBytes(message, "audio").String())
						if errDecode != nil {
							t.Error(errDecode)
						}
						received += len(audio)
					case "input_audio_buffer.commit":
						_ = conn.WriteJSON(gin.H{"type": "input_audio_buffer.committed"})
						_ = conn.WriteJSON(tc.event)
						return
					}
				}
			}))
			defer upstream.Close()
			manager := auth.NewManager(nil, nil, nil)
			manager.RegisterExecutor(&captureExecutor{})
			registerCredential(t, manager, &auth.Auth{ID: "transcribe-oauth", Provider: "codex", Status: auth.StatusActive, Metadata: map[string]any{"access_token": "test-oauth"}})
			handler := NewHandler(manager, nil)
			defer handler.Close()
			handler.sidebandAPIBaseURL = "ws" + strings.TrimPrefix(upstream.URL, "http")
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest("POST", "/v1/audio/transcriptions", nil)
			handler.Transcribe(c, tc.pcm, tc.rate, tc.language)
			if rec.Code != tc.status {
				t.Fatalf("status %d: %s", rec.Code, rec.Body)
			}
			if got := ojson.GetBytes(rec.Body.Bytes(), "text"); tc.status == 200 && (!got.Exists() || got.String() != tc.want) {
				t.Fatalf("unexpected transcript: %s", rec.Body)
			}
			if received != tc.upstreamBytes {
				t.Fatalf("upstream got %d bytes, want %d", received, tc.upstreamBytes)
			}
		})
	}
}

// A failed connection must answer with an OpenAI error and must not panic.
func TestTranscribeConnectionFailures(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer upstream.Close()
	for _, tc := range []struct {
		name       string
		credential bool
		status     int
	}{{"no account", false, 503}, {"handshake refused", true, 502}} {
		t.Run(tc.name, func(t *testing.T) {
			manager := auth.NewManager(nil, nil, nil)
			manager.RegisterExecutor(&captureExecutor{})
			if tc.credential {
				registerCredential(t, manager, &auth.Auth{ID: "refused-oauth", Provider: "codex", Status: auth.StatusActive, Metadata: map[string]any{"access_token": "test-oauth"}})
			}
			handler := NewHandler(manager, nil)
			defer handler.Close()
			handler.sidebandAPIBaseURL = "ws" + strings.TrimPrefix(upstream.URL, "http")
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest("POST", "/v1/audio/transcriptions", nil)
			handler.Transcribe(c, make([]byte, 48000), 24000, "")
			if rec.Code != tc.status || ojson.GetBytes(rec.Body.Bytes(), "error.message").String() == "" {
				t.Fatalf("status %d: %s", rec.Code, rec.Body)
			}
		})
	}
}

func TestUpsampleInterpolates(t *testing.T) {
	// 0, 300, -300 at 16 kHz become 0, 200, 100, -300 at 24 kHz.
	got := upsample([]byte{0, 0, 0x2c, 0x01, 0xd4, 0xfe}, 16000)
	if want := []byte{0, 0, 200, 0, 100, 0, 0xd4, 0xfe}; !bytes.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
