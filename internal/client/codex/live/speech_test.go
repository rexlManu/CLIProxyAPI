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
		name    string
		status  int
		options string
	}{
		{"audio", 200, ""},
		{"directions", 200, `,"speed":1.2,"voice":"cedar","instructions":"Speak softly."`},
		{"error", 502, ""},
	} {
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
				if tc.options != "" {
					_, update, errUpdate := conn.ReadMessage()
					if errUpdate != nil || ojson.GetBytes(update, "type").String() != "session.update" ||
						ojson.GetBytes(update, "session.audio.output.speed").Float() != 1.2 ||
						ojson.GetBytes(update, "session.audio.output.voice").String() != "cedar" ||
						ojson.GetBytes(update, "session.audio.output.format.rate").Int() != 24000 {
						t.Error("missing session audio settings")
					}
				}
				_, item, err := conn.ReadMessage()
				if err != nil || ojson.GetBytes(item, "item.content.0.text").String() != "Hallo Welt" {
					t.Error("missing text")
				}
				_, response, err := conn.ReadMessage()
				if err != nil || ojson.GetBytes(response, "type").String() != "response.create" ||
					ojson.GetBytes(response, "response.reasoning.effort").String() != "minimal" {
					t.Error("missing response request")
				}
				if tc.options == "" && ojson.GetBytes(response, "response.audio.output.voice").String() != "marin" {
					t.Error("missing voice")
				}
				directions := ojson.GetBytes(response, "response.instructions").String()
				if !strings.HasPrefix(directions, "Read the user text exactly") || strings.Contains(directions, "Speak softly.") != (tc.options != "") {
					t.Error("unexpected speech directions")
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
			handler.Speech(c, []byte(`{"input":"Hallo Welt","response_format":"mp3"`+tc.options+`}`))
			if rec.Code != tc.status {
				t.Fatalf("status %d", rec.Code)
			}
			if tc.status == 200 && (rec.Header().Get("Content-Type") != "audio/mpeg" || rec.Body.Len() < 1000 || rec.Body.Bytes()[0] != 0xff) {
				t.Fatal("expected MP3 frames")
			}
		})
	}
}

func TestSpeechRejectsInvalidDirectionsBeforeAuthentication(t *testing.T) {
	for _, options := range []string{`"speed":0`, `"speed":0.24`, `"speed":1.51`, `"speed":"fast"`, `"instructions":"` + strings.Repeat("ü", 1001) + `"`} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		new(Handler).Speech(c, []byte(`{"input":"Hallo",`+options+`}`))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("expected 400, got %d", rec.Code)
		}
	}
}
