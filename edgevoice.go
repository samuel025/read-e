package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Microsoft Edge's neural voices, through the `edge-tts` Python package. Unlike the
// Piper voice this is ONLINE: the text being read is sent to Microsoft's speech
// service. It is opt-in (`read-e --install-edge-voice`) and uses an unofficial
// endpoint, so it can stop working; read aloud then falls back to the next engine.

// defaultEdgeVoice can be overridden with the READ_E_EDGE_VOICE environment variable
// (list voices with `edge-tts --list-voices`).
const defaultEdgeVoice = "en-US-AriaNeural"

func edgeVoice() string {
	if v := strings.TrimSpace(os.Getenv("READ_E_EDGE_VOICE")); v != "" {
		return v
	}
	return defaultEdgeVoice
}

// findEdge locates the edge-tts program installed by --install-edge-voice.
func findEdge() (string, bool) {
	bin := filepath.Join(speechDataDir(), "edge-venv", "bin", "edge-tts")
	if st, err := os.Stat(bin); err == nil && !st.IsDir() {
		return bin, true
	}
	return "", false
}

// edgeRate maps a speed multiplier to edge-tts's relative rate ("+25%").
func edgeRate(speed float64) string {
	pct := int(math.Round((normalizeSpeed(speed) - 1) * 100))
	pct = clampInt(pct, -50, 100)
	return fmt.Sprintf("%+d%%", pct)
}

// synthesizeEdge renders text to MP3 bytes.
func synthesizeEdge(bin, text string, speed float64) ([]byte, error) {
	dir, err := os.MkdirTemp("", "read-e-edge-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	in, out := filepath.Join(dir, "in.txt"), filepath.Join(dir, "out.mp3")
	if err := os.WriteFile(in, []byte(text), 0o600); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	// "=" forms so a value starting with "-" is not read as an option
	cmd := exec.CommandContext(ctx, bin, "--file", in, "--voice="+edgeVoice(), "--rate="+edgeRate(speed), "--write-media", out)
	if msg, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("edge-tts: %v: %s", err, strings.TrimSpace(string(msg)))
	}
	data, err := os.ReadFile(out)
	if err != nil || len(data) == 0 {
		return nil, fmt.Errorf("edge-tts produced no audio")
	}
	return data, nil
}

// mp3Player returns a command that plays MP3 from stdin at the given gain (1 = normal).
func mp3Player(gain float64) ([]string, bool) {
	g := strconv.FormatFloat(gain, 'f', 2, 64)
	if _, err := exec.LookPath("ffplay"); err == nil {
		return []string{"ffplay", "-nodisp", "-autoexit", "-loglevel", "quiet", "-af", "volume=" + g, "-i", "-"}, true
	}
	if _, err := exec.LookPath("mpv"); err == nil {
		return []string{"mpv", "--no-video", "--really-quiet", "--af=lavfi=[volume=" + g + "]", "-"}, true
	}
	if _, err := exec.LookPath("mpg123"); err == nil {
		return []string{"mpg123", "-q", "-f", strconv.Itoa(int(gain * 32768)), "-"}, true
	}
	return nil, false
}

// installEdgeVoice implements `read-e --install-edge-voice`; it returns the exit code.
func installEdgeVoice() int {
	dir := filepath.Join(speechDataDir(), "edge-venv")
	fmt.Println("Installing the Microsoft Edge neural voice (edge-tts) into", dir)
	fmt.Println("Note: with this voice the text you read aloud is sent to Microsoft's online speech service.")
	if _, ok := mp3Player(1); !ok {
		fmt.Fprintln(os.Stderr, "no MP3 player found; install one first (e.g. sudo apt install ffmpeg)")
		return 1
	}
	steps := [][]string{
		{"python3", "-m", "venv", dir},
		{filepath.Join(dir, "bin", "pip"), "install", "--upgrade", "edge-tts"},
	}
	for _, step := range steps {
		cmd := exec.Command(step[0], step[1:]...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			fmt.Fprintln(os.Stderr, "failed:", strings.Join(step, " "), "-", err)
			fmt.Fprintln(os.Stderr, "(on Debian/Ubuntu the venv step needs: sudo apt install python3-venv)")
			return 1
		}
	}
	bin, ok := findEdge()
	if !ok {
		fmt.Fprintln(os.Stderr, "installed, but edge-tts could not be located")
		return 1
	}
	fmt.Println("Testing (needs internet)")
	if data, err := synthesizeEdge(bin, "Reading aloud is ready.", 1); err != nil || len(data) < 2000 {
		fmt.Fprintln(os.Stderr, "the voice did not produce audio:", err)
		return 1
	}
	fmt.Println("Done. Restart read e. Set READ_E_EDGE_VOICE to change the voice (default", defaultEdgeVoice+").")
	return 0
}
