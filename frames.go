package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Last resort for videos: when Mealie's own AI import (which listens to the video)
// found no steps, the bot downloads the video, grabs evenly spaced frames and gives
// them to Mealie's AI import as pictures. That reads recipes that are only shown as
// text on the screen.

const (
	videoTimeout   = 4 * time.Minute
	videoMaxSize   = "150M"
	videoMaxLength = 600 // seconds; longer videos are skipped
)

type frame struct {
	Name string
	Data []byte
}

// haveVideoTools is a variable so tests can switch it. Without yt-dlp and ffmpeg
// (for example in a container that has only the bot) the frame step is skipped.
var haveVideoTools = func() bool {
	for _, t := range []string{"yt-dlp", "ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(t); err != nil {
			return false
		}
	}
	return true
}

// grabFrames is a variable so tests can replace the download.
var grabFrames = func(link string) ([]frame, error) {
	dir, err := os.MkdirTemp("", "recipelink-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(context.Background(), videoTimeout)
	defer cancel()

	// "--" keeps the link from ever being read as an option.
	out, err := exec.CommandContext(ctx, "yt-dlp", "--no-playlist", "--no-warnings", "--quiet",
		"--max-filesize", videoMaxSize, "--match-filters", fmt.Sprintf("duration<=%d", videoMaxLength),
		"-f", "b[height<=720]/b", "-o", filepath.Join(dir, "video.%(ext)s"), "--", link).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("yt-dlp: %w: %s", err, tail(out))
	}
	vids, _ := filepath.Glob(filepath.Join(dir, "video.*"))
	if len(vids) == 0 {
		return nil, fmt.Errorf("no video was downloaded (not a video, or too long or large)")
	}
	return extractFrames(ctx, vids[0], dir, cfg.Frames)
}

// extractFrames takes n evenly spaced frames, narrowed to at most 1024 px wide.
func extractFrames(ctx context.Context, video, dir string, n int) ([]frame, error) {
	rate := "1/2"
	if o, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-show_entries", "format=duration",
		"-of", "csv=p=0", video).Output(); err == nil {
		if d, err := strconv.ParseFloat(strings.TrimSpace(string(o)), 64); err == nil && d > 0 {
			rate = strconv.FormatFloat(float64(n)/d, 'f', 4, 64)
		}
	}
	pattern := filepath.Join(dir, "frame%02d.jpg")
	if out, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-i", video,
		"-vf", "fps="+rate+",scale='min(1024,iw)':-2", "-frames:v", strconv.Itoa(n), "-q:v", "4", pattern).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("ffmpeg: %w: %s", err, tail(out))
	}
	files, _ := filepath.Glob(filepath.Join(dir, "frame*.jpg"))
	sort.Strings(files)
	var frames []frame
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		frames = append(frames, frame{filepath.Base(f), b})
	}
	if len(frames) == 0 {
		return nil, fmt.Errorf("no frames could be taken from the video")
	}
	return frames, nil
}

func tail(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[len(s)-300:]
	}
	return s
}
