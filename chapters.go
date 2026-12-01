package main

import (
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
)

type chapter struct {
	Seconds          int
	Timestamp, Title string
}

// RPP strings may use double quotes, single quotes or backticks. Only project
// markers count; item/take markers are deliberately ignored.
func readChapters(path string) ([]chapter, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var markers []struct {
		position float64
		title    string
	}
	depth, starts, ends := 0, 0, 0
	start, end := 0.0, 0.0
	for lineNo, line := range strings.Split(strings.TrimPrefix(string(data), "\ufeff"), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "<") {
			depth++
			continue
		}
		if line == ">" {
			depth--
			continue
		}
		fields := strings.Fields(line)
		if depth > 1 || len(fields) == 0 || fields[0] != "MARKER" {
			continue
		}
		if len(fields) < 4 {
			return nil, fmt.Errorf("incomplete marker at line %d", lineNo+1)
		}
		rest := line
		for i := 0; i < 3; i++ {
			rest = strings.TrimSpace(rest[len(strings.Fields(rest)[0]):])
		}
		name := strings.Fields(rest)[0]
		if strings.ContainsRune("\"'`", rune(rest[0])) {
			closing := strings.IndexByte(rest[1:], rest[0])
			if closing < 0 {
				return nil, fmt.Errorf("unclosed marker name at line %d", lineNo+1)
			}
			name = rest[1 : closing+1]
		}
		if name != "=START" && name != "=END" && !strings.HasPrefix(name, "CHAP=") {
			continue
		}
		position, err := strconv.ParseFloat(fields[2], 64)
		if err != nil || math.IsNaN(position) || math.IsInf(position, 0) {
			return nil, fmt.Errorf("invalid marker position at line %d", lineNo+1)
		}
		switch name {
		case "=START":
			start = position
			starts++
		case "=END":
			end = position
			ends++
		default:
			markers = append(markers, struct {
				position float64
				title    string
			}{position, strings.TrimPrefix(name, "CHAP=")})
		}
	}
	if len(markers) == 0 {
		return nil, nil
	}
	if starts != 1 || ends > 1 || (ends == 1 && end <= start) {
		return nil, fmt.Errorf("chapter extraction needs one =START and at most one later =END")
	}
	sort.SliceStable(markers, func(i, j int) bool { return markers[i].position < markers[j].position })
	var chapters []chapter
	for _, marker := range markers {
		if marker.position < start || (ends == 1 && marker.position >= end) {
			continue
		}
		seconds := int(marker.position - start)
		chapters = append(chapters, chapter{seconds, timestamp(seconds), marker.title})
	}
	return chapters, nil
}

func timestamp(seconds int) string {
	return fmt.Sprintf("%02d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
}

func youtubeChapters(chapters []chapter) []chapter {
	if len(chapters) == 0 {
		return nil
	}
	result := append([]chapter(nil), chapters...)
	if result[0].Seconds > 0 {
		result = append([]chapter{{0, "00:00:00", "Начало"}}, result...)
	}
	return result
}
