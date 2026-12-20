package live

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestSpeech(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{{"audio", 200}, {"error", 502}} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := exec.LookPath("lame"); tc.status == 200 && err != nil {
				t.Skip("requires lame")
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("model") != speechModel || r.Header.Get("Authorization") != "Bearer test-oauth" {
					t.Error("wrong model or auth")
				}
				var upgrader websocket.Upgrader
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer func() { _ = conn.Close() }()
				_, item, err := conn.ReadMessage()
				if err != nil || ojson.GetBytes(item, "item.content.0.text").String() != "Hallo Welt" {
					t.Error("missing text")
				}
				_, response, err := conn.ReadMessage()
				if err != nil || ojson.GetBytes(response, "response.audio.output.voice").String() != "marin" {
					t.Error("missing voice")
				}
				if tc.status != 200 {
					_ = conn.WriteJSON(gin.H{"type": "error"})
					return
				}
				for range 2 {
					if errWrite := conn.WriteJSON(gin.H{"type": "response.output_audio.delta", "delta": make([]byte, 12000)}); errWrite != nil {
						t.Error(errWrite)
						return
					}
				}
				_ = conn.WriteJSON(gin.H{"type": "response.done", "response": gin.H{"status": "completed"}})
			}))
			defer upstream.Close()
			manager := auth.NewManager(nil, nil, nil)
			manager.RegisterExecutor(&captureExecutor{})
			registerCredential(t, manager, &auth.Auth{ID: "speech-oauth", Provider: "codex", Status: auth.StatusActive, Metadata: map[string]any{"access_token": "test-oauth"}})
			handler := NewHandler(manager, nil)
			defer handler.Close()
			handler.sidebandAPIBaseURL = "ws" + strings.TrimPrefix(upstream.URL, "http")
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest("POST", "/v1/audio/speech", nil)
			handler.Speech(c, []byte(`{"input":"Hallo Welt","voice":"marin","response_format":"mp3"}`))
			if rec.Code != tc.status {
				t.Fatalf("status %d", rec.Code)
			}
			if tc.status == 200 && (rec.Header().Get("Content-Type") != "audio/mpeg" || rec.Body.Len() < 1000 || rec.Body.Bytes()[0] != 0xff) {
				t.Fatal("expected MP3 frames")
			}
		})
	}
}
