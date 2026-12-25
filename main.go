package main

import (
	"bufio"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"html"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed index.html
var indexTemplate string

type Station struct {
	Name string
	URL  string
}

type StatusResp struct {
	Active    bool    `json:"active"`
	Text      string  `json:"text"`
	URL       string  `json:"url"`
	TimePos   float64 `json:"time_pos"`
	SeekStart float64 `json:"seek_start"`
	SeekEnd   float64 `json:"seek_end"`
}

var (
	sockPath   string
	listPath   string
	listenAddr string
	mu         sync.Mutex
)

func readStations() []Station {
	data, err := os.ReadFile(listPath)
	if err != nil {
		return nil
	}
	var list []Station
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "|", 2)
		if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			list = append(list, Station{Name: parts[0], URL: parts[1]})
		}
	}
	return list
}

func writeStations(list []Station) error {
	var b strings.Builder
	for _, s := range list {
		b.WriteString(s.Name + "|" + s.URL + "\n")
	}
	return os.WriteFile(listPath, []byte(b.String()), 0644)
}

func decodeB64Param(rawParam string) (string, error) {
	b64 := strings.NewReplacer("_", "/", "-", "+").Replace(rawParam)
	if rem := len(b64) % 4; rem > 0 {
		b64 += strings.Repeat("=", 4-rem)
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

func mpvBulk(commands [][]any) map[int]any {
	conn, err := net.DialTimeout("unix", sockPath, 300*time.Millisecond)
	if err != nil {
		return nil
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(500 * time.Millisecond))

	var payload []byte
	for i, cmd := range commands {
		b, _ := json.Marshal(map[string]any{
			"command":    cmd,
			"request_id": i + 1,
		})
		payload = append(payload, b...)
		payload = append(payload, '\n')
	}
	conn.Write(payload)

	results := make(map[int]any)
	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		var res struct {
			ReqID int    `json:"request_id"`
			Error string `json:"error"`
			Data  any    `json:"data"`
		}
		if json.Unmarshal(scanner.Bytes(), &res) == nil && res.ReqID > 0 {
			if res.Error == "success" {
				results[res.ReqID] = res.Data
			}
			if len(results) == len(commands) {
				break
			}
		}
	}
	return results
}

func fmtTime(sec float64) string {
	t := int(sec)
	if t < 0 {
		t = 0
	}
	hr, min, s := t/3600, (t%3600)/60, t%60
	if hr > 0 {
		return fmt.Sprintf("%02d:%02d:%02d", hr, min, s)
	}
	return fmt.Sprintf("%02d:%02d", min, s)
}

func main() {
	flag.StringVar(&sockPath, "sock", "/tmp/radio-mpv.sock", "path to mpv socket")
	flag.StringVar(&listPath, "list", "stations.txt", "path to stations.txt")
	flag.StringVar(&listenAddr, "addr", ":9191", "listen address")
	flag.Parse()

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if r.URL.RawQuery != "" {
			handleQuery(w, r.URL.RawQuery)
			return
		}
		mu.Lock()
		stations := readStations()
		mu.Unlock()

		var btns strings.Builder
		for i, st := range stations {
			n := i + 1
			fmt.Fprintf(&btns,
				`<div class="row"><button class="st" id="b%d" data-url="%s" onclick="cmd('%d')">%s</button><button class="del" onclick="delSt('%d',this)">✕</button></div>`,
				n, html.EscapeString(st.URL), n, html.EscapeString(st.Name), n,
			)
		}
		page := strings.Replace(indexTemplate, "{{BUTTONS}}", btns.String(), 1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(page))
	})

	http.ListenAndServe(listenAddr, nil)
}

func handleQuery(w http.ResponseWriter, q string) {
	switch {
	case q == "stop":
		mpvBulk([][]any{{"stop"}})
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write([]byte("Остановлено"))

	case strings.HasPrefix(q, "seek="):
		pos, err := strconv.ParseFloat(strings.TrimPrefix(q, "seek="), 64)
		if err == nil {
			mpvBulk([][]any{{"seek", pos, "absolute"}})
		}
		w.WriteHeader(http.StatusOK)

	case strings.HasPrefix(q, "play="):
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		targetURL, err := decodeB64Param(strings.TrimPrefix(q, "play="))
		if err != nil || (!strings.HasPrefix(targetURL, "http://") && !strings.HasPrefix(targetURL, "https://")) {
			w.Write([]byte("Ошибка: ссылка должна начинаться с http:// или https://"))
			return
		}
		mpvBulk([][]any{{"loadfile", targetURL, "replace"}})
		w.Write([]byte("OK"))

	case strings.HasPrefix(q, "add="):
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		decoded, err := decodeB64Param(strings.TrimPrefix(q, "add="))
		if err != nil {
			w.Write([]byte("Ошибка декодирования"))
			return
		}
		parts := strings.SplitN(decoded, "|", 2)
		if len(parts) != 2 || parts[0] == "" || (!strings.HasPrefix(parts[1], "http://") && !strings.HasPrefix(parts[1], "https://")) {
			w.Write([]byte("Ошибка: ссылка должна начинаться с http:// или https://"))
			return
		}
		mu.Lock()
		list := readStations()
		list = append(list, Station{Name: strings.TrimSpace(parts[0]), URL: strings.TrimSpace(parts[1])})
		writeStations(list)
		mu.Unlock()
		w.Write([]byte("OK"))

	case strings.HasPrefix(q, "del="):
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		num, err := strconv.Atoi(strings.TrimPrefix(q, "del="))
		mu.Lock()
		defer mu.Unlock()
		list := readStations()
		if err != nil || num < 1 || num > len(list) {
			w.Write([]byte("Ошибка номера"))
			return
		}
		list = append(list[:num-1], list[num:]...)
		writeStations(list)
		w.Write([]byte("OK"))

	case q == "now":
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		res := mpvBulk([][]any{
			{"get_property", "media-title"},             // 1
			{"get_property", "path"},                    // 2
			{"get_property", "playback-time"},           // 3
			{"get_property", "demuxer-cache-duration"},  // 4
			{"get_property", "demuxer-cache-state"},     // 5
			{"get_property", "audio-codec-name"},        // 6
			{"get_property", "audio-params/samplerate"}, // 7
			{"get_property", "audio-bitrate"},           // 8
			{"get_property", "duration"},                // 9
		})
		title, _ := res[1].(string)
		if title == "" {
			json.NewEncoder(w).Encode(StatusResp{Active: false, Text: "Нет потока"})
			return
		}
		curURL, _ := res[2].(string)
		timeSec, _ := res[3].(float64)
		cacheSec, _ := res[4].(float64)
		duration, _ := res[9].(float64)

		var cacheKB int
		seekStart := 0.0
		seekEnd := timeSec + cacheSec
		if state, ok := res[5].(map[string]any); ok {
			if fw, ok := state["fw-bytes"].(float64); ok {
				cacheKB = int(fw) / 1024
			}
			if ranges, ok := state["seekable-ranges"].([]any); ok && len(ranges) > 0 {
				if first, ok := ranges[0].(map[string]any); ok {
					if s, ok := first["start"].(float64); ok {
						seekStart = s
					}
				}
				if last, ok := ranges[len(ranges)-1].(map[string]any); ok {
					if e, ok := last["end"].(float64); ok {
						seekEnd = e
					}
				}
			}
		}
		if duration > 0 {
			seekStart = 0
			seekEnd = duration
		}

		codec, _ := res[6].(string)
		rate, _ := res[7].(float64)
		bitrate, _ := res[8].(float64)

		var info strings.Builder
		fmt.Fprintf(&info, "%s\nTime: %s | Cache: %.1fs / %dKB", title, fmtTime(timeSec), cacheSec, cacheKB)
		if codec != "" {
			fmt.Fprintf(&info, "\n[%s %.0f Hz", codec, rate)
			if bitrate > 0 {
				fmt.Fprintf(&info, " · %.0f kbps", bitrate/1000)
			}
			info.WriteString("]")
		}

		json.NewEncoder(w).Encode(StatusResp{
			Active:    true,
			Text:      info.String(),
			URL:       curURL,
			TimePos:   timeSec,
			SeekStart: seekStart,
			SeekEnd:   seekEnd,
		})

	default:
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		num, err := strconv.Atoi(q)
		mu.Lock()
		list := readStations()
		mu.Unlock()
		if err != nil || num < 1 || num > len(list) {
			w.Write([]byte("Станция не найдена"))
			return
		}
		st := list[num-1]
		mpvBulk([][]any{{"loadfile", st.URL, "replace"}})
		w.Write([]byte("Запуск: " + st.Name))
	}
}
