package live

import (
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	log "github.com/sirupsen/logrus"
)

const (
	transcriptionModel = "gpt-live-transcribe"
	transcriptionRate  = 24000
	// The upstream refuses to transcribe less than 100 ms of 16-bit audio.
	minTranscriptionBytes = transcriptionRate / 10 * 2
	transcriptionTimeout  = 2 * time.Minute
)

// Transcribe turns one recording into text in one isolated Codex Realtime session.
// It takes 16-bit mono PCM of at most 24 kHz and an optional ISO 639-1 language hint.
func (h *Handler) Transcribe(c *gin.Context, pcm []byte, rate int, language string) {
	if rate < 8000 || rate > transcriptionRate {
		writeRealtimeError(c, 400, "expected a sample rate from 8000 to 24000 Hz", "invalid_request_error", "invalid_sample_rate")
		return
	}
	ctx, conn, closeConn := h.dialRealtime(c, defaultStandardRealtimeModel)
	if conn == nil {
		return
	}
	defer closeConn()
	deadline := time.Now().Add(transcriptionTimeout)
	_ = conn.SetWriteDeadline(deadline)
	_ = conn.SetReadDeadline(deadline)
	text, err := transcribe(conn, upsample(pcm, rate), language)
	if err != nil {
		if !errors.Is(ctx.Err(), context.Canceled) {
			log.WithError(err).Warn("codex realtime: transcription failed")
		}
		writeRealtimeError(c, 502, "Realtime transcription failed", "api_error", "transcription_failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"text": text})
}

func transcribe(conn *websocket.Conn, pcm []byte, language string) (string, error) {
	transcription := gin.H{"model": transcriptionModel}
	if language != "" {
		transcription["languages"] = []string{language}
	}
	input := gin.H{
		"format":         gin.H{"type": "audio/pcm", "rate": transcriptionRate},
		"transcription":  transcription,
		"turn_detection": nil,
	}
	session := gin.H{"type": "realtime", "audio": gin.H{"input": input}}
	if err := conn.WriteJSON(gin.H{"type": "session.update", "session": session}); err != nil {
		return "", err
	}
	if missing := minTranscriptionBytes - len(pcm); missing > 0 {
		pcm = append(pcm, make([]byte, missing)...)
	}
	const chunk = 240000 // five seconds
	for start := 0; start < len(pcm); start += chunk {
		audio := pcm[start:min(start+chunk, len(pcm))]
		if err := conn.WriteJSON(gin.H{"type": "input_audio_buffer.append", "audio": audio}); err != nil {
			return "", err
		}
	}
	if err := conn.WriteJSON(gin.H{"type": "input_audio_buffer.commit"}); err != nil {
		return "", err
	}
	for {
		var event struct {
			Type       string          `json:"type"`
			Transcript string          `json:"transcript"`
			Error      json.RawMessage `json:"error"`
		}
		if err := conn.ReadJSON(&event); err != nil {
			return "", err
		}
		switch event.Type {
		case "conversation.item.input_audio_transcription.completed":
			return strings.TrimSpace(event.Transcript), nil
		case "error", "conversation.item.input_audio_transcription.failed":
			return "", errors.New("upstream error: " + string(event.Error))
		}
	}
}

// upsample converts 16-bit mono PCM to 24 kHz by linear interpolation, which is enough for speech.
func upsample(pcm []byte, rate int) []byte {
	if rate == transcriptionRate {
		return pcm
	}
	sample := func(i int) int { return int(int16(binary.LittleEndian.Uint16(pcm[i*2:]))) }
	samples := len(pcm) / 2
	out := make([]byte, 0, samples*transcriptionRate/rate*2+2)
	for i := range samples * transcriptionRate / rate {
		position := i * rate
		at, rest := position/transcriptionRate, position%transcriptionRate
		value := sample(at)
		if at+1 < samples {
			value += (sample(at+1) - value) * rest / transcriptionRate
		}
		out = binary.LittleEndian.AppendUint16(out, uint16(int16(value)))
	}
	return out
}
