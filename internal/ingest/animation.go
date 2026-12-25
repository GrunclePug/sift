package ingest

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/grunclepug/sift/internal/config"
	"github.com/grunclepug/sift/internal/store"
)

// isZIP reports whether an address ends like that of a ZIP file.
func isZIP(address string) bool {
	return extFromURLOrDefault(address, "") == "zip"
}

// isUgoira reports whether an address is that of an animation on Pixiv, which is a
// ZIP file with a picture for each frame. Nothing plays that, so gallery-dl makes
// a video of it. A page with videos can have an address that ends in .zip too.
func isUgoira(address string) bool {
	return isZIP(address) && strings.Contains(address, "_ugoira")
}

// isAnimation reports whether an item is such an animation, and not one that an
// older version queued as a picture.
func isAnimation(item store.Item) bool {
	return item.MediaType != store.MediaImage && isUgoira(item.RemoteMediaURL)
}

// savedAsZIP reports whether an item is a ZIP file, which older versions
// queued as a picture.
func savedAsZIP(item store.Item) bool {
	return item.MediaType == store.MediaImage && (isZIP(item.RemoteMediaURL) || filepath.Ext(item.StagedPath) == ".zip")
}

var errZIP = errors.New("this is a ZIP file, not a picture. If it is an animation from Pixiv, reject it, take it off the rejected list, and run a Full Rescan of a source that includes videos")

// animationLength returns for how many seconds the frames that gallery-dl lists
// for an animation are shown. It returns 0 for any other file.
func animationLength(meta map[string]any) float64 {
	frames, _ := meta["frames"].([]any)
	ms := 0
	for _, frame := range frames {
		if frame, ok := frame.(map[string]any); ok {
			ms += max(intField(frame, "delay"), 0)
		}
	}
	return float64(ms) / 1000
}

// animationArgs makes gallery-dl turn an animation into a video that shows each
// frame for as long as the site does. Its own --ugoira mp4 rounds these times, or
// shows the last frame for too long.
func animationArgs(cfg config.Config, item store.Item) ([]string, error) {
	encoder := []string{
		"-c:v", "libx264", "-crf", "18", "-pix_fmt", "yuv420p", "-an",
		"-enc_time_base", "1/1000", "-video_track_timescale", "1000", // the times are in milliseconds
		"-bf", "0", // or the video would end too early
	}
	if ms := math.Round(item.DurationSeconds * 1000); ms > 0 {
		// In this mode, ffmpeg only learns when each frame starts, and guesses when
		// the last one ends.
		encoder = append(encoder, "-bsf:v", fmt.Sprintf(`setts=duration=if(eq(NEXT_PTS\,NOPTS)\,max(%.0f-PTS\,1)\,NEXT_PTS-PTS)`, ms))
	}
	ugoira, err := json.Marshal([]map[string]any{{
		"name": "ugoira", "mode": "image2", "extension": "mp4", "keep-files": true,
		"ffmpeg-location": cfg.FFmpegBin, "ffmpeg-args": encoder,
	}})
	return []string{
		// With settings of their own, users can have gallery-dl make other videos of an
		// animation, skip one that it already had, or hide that ffmpeg failed.
		"-o", "extractor.postprocessors=[]", "-o", "extractor.pixiv.postprocessors=[]", "-o", "extractor.pixiv.work.postprocessors=[]",
		"-o", "postprocess=true", "-o", "postprocessor-options=null", "-o", "archive=null", "-o", "part=true", "-o", "part-directory=null",
		"-o", "postprocessors=" + string(ugoira),
	}, err
}

// animationVideo returns the video that gallery-dl made of an animation in dir.
// Its exit status doesn't tell whether that worked, so output, which is all that
// it and ffmpeg wrote, explains an error.
func animationVideo(dir, output string) (Downloaded, error) {
	files, err := os.ReadDir(dir)
	if err != nil {
		return Downloaded{}, err
	}
	if len(files) == 0 {
		return Downloaded{}, errNoMedia
	}
	var videos []string
	failed := false
	for _, file := range files {
		switch strings.ToLower(filepath.Ext(file.Name())) {
		case ".mp4":
			videos = append(videos, filepath.Join(dir, file.Name()))
		case ".part":
			failed = true // the ZIP file only gets its name after ffmpeg made a whole video
		}
	}
	switch {
	case failed || len(videos) == 0:
		return Downloaded{}, fmt.Errorf("gallery-dl and ffmpeg made no video of the animation (%s)", truncateText(output, 400))
	case len(videos) > 1:
		return Downloaded{}, errSeveralFiles
	}
	return Downloaded{Path: videos[0]}, nil
}
