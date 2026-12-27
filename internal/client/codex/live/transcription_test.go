package live

import (
	"bytes"
	"errors"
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

type unsignableExecutor struct{ captureExecutor }

func (*unsignableExecutor) PrepareRequest(*http.Request, *auth.Auth) error {
	return errors.New("no usable token")
}

// A broken account must not look like an upstream outage.
func TestRealtimeReportsUnusableCredentials(t *testing.T) {
	manager := auth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(&unsignableExecutor{})
	registerCredential(t, manager, &auth.Auth{ID: "unsignable-oauth", Provider: "codex", Status: auth.StatusActive, Metadata: map[string]any{"access_token": "test-oauth"}})
	handler := NewHandler(manager, nil)
	defer handler.Close()
	for path, call := range map[string]func(*gin.Context){
		"/v1/audio/transcriptions": func(c *gin.Context) { handler.Transcribe(c, make([]byte, 48000), 24000, "") },
		"/v1/audio/speech":         func(c *gin.Context) { handler.Speech(c, []byte(`{"input":"Hallo"}`)) },
	} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest("POST", path, nil)
		call(c)
		if got := ojson.GetBytes(rec.Body.Bytes(), "error.message").String(); rec.Code != 503 || got != errRealtimeCredentials.Error() {
			t.Errorf("%s: status %d: %s", path, rec.Code, rec.Body)
		}
	}
}

// Ten minutes in one session lose most of their text, so sections must stay short and complete.
func TestSplitAtPausesCutsInSilence(t *testing.T) {
	const second = transcriptionRate * 2
	pcm := bytes.Repeat([]byte{0xe8, 0x03}, 50*transcriptionRate)
	clear(pcm[14*second : 14*second+second/2])
	clear(pcm[31*second : 31*second+second/2])
	sections := splitAtPauses(pcm)
	if len(sections) != 3 || !bytes.Equal(bytes.Join(sections, nil), pcm) {
		t.Fatalf("got %d sections, or samples changed", len(sections))
	}
	position := 0
	for _, section := range sections[:2] {
		position += len(section)
		if len(section) > maxTranscriptionSection || pcm[position-2] != 0 || pcm[position] != 0 {
			t.Fatalf("cut at %d is not in a pause", position)
		}
	}
	if short := pcm[:maxTranscriptionSection]; len(splitAtPauses(short)) != 1 {
		t.Fatal("a short recording must stay whole")
	}
}

// Sections finish in any order, but the text must follow the recording.
func TestTranscribeJoinsSectionsInOrder(t *testing.T) {
	firstDone := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var upgrader websocket.Upgrader
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		loud := false
		for {
			_, message, errRead := conn.ReadMessage()
			if errRead != nil {
				t.Error(errRead)
				return
			}
			switch ojson.GetBytes(message, "type").String() {
			case "input_audio_buffer.append":
				audio, _ := base64.StdEncoding.DecodeString(ojson.GetBytes(message, "audio").String())
				loud = loud || audio[0] != 0
			case "input_audio_buffer.commit":
				text := "zweiter Teil."
				if loud {
					text = "Erster Teil,"
					<-firstDone
				} else {
					defer close(firstDone)
				}
				_ = conn.WriteJSON(gin.H{"type": "conversation.item.input_audio_transcription.completed", "transcript": text})
				return
			}
		}
	}))
	defer upstream.Close()
	manager := auth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(&captureExecutor{})
	registerCredential(t, manager, &auth.Auth{ID: "sections-oauth", Provider: "codex", Status: auth.StatusActive, Metadata: map[string]any{"access_token": "test-oauth"}})
	handler := NewHandler(manager, nil)
	defer handler.Close()
	handler.sidebandAPIBaseURL = "ws" + strings.TrimPrefix(upstream.URL, "http")
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("POST", "/v1/audio/transcriptions", nil)
	pcm := make([]byte, 25*transcriptionRate*2)
	copy(pcm, bytes.Repeat([]byte{0xe8, 0x03}, 8*transcriptionRate))
	handler.Transcribe(c, pcm, transcriptionRate, "de")
	if got := ojson.GetBytes(rec.Body.Bytes(), "text").String(); got != "Erster Teil, zweiter Teil." {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
}

func TestUpsampleInterpolates(t *testing.T) {
	// 0, 300, -300 at 16 kHz become 0, 200, 100, -300 at 24 kHz.
	got := upsample([]byte{0, 0, 0x2c, 0x01, 0xd4, 0xfe}, 16000)
	if want := []byte{0, 0, 200, 0, 100, 0, 0xd4, 0xfe}; !bytes.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
