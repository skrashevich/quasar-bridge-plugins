// RuBERT Tiny is a persistent stdio classifier for Quasar Bridge.
package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
)

type classification struct {
	Route      string  `json:"route"`
	Command    string  `json:"command,omitempty"`
	Confidence float64 `json:"confidence"`
}

type prototype struct {
	route     string
	embedding vector
}
type classifier struct {
	*encoder
	mean     vector
	examples []prototype
	commands map[string]vector
}

func normalise(v vector) vector {
	length := float32(math.Sqrt(float64(dot(v[:], v[:]))))
	if length > 0 {
		for i := range v {
			v[i] /= length
		}
	}
	return v
}
func (c *classifier) center(v vector) vector {
	for i := range v {
		v[i] -= c.mean[i]
	}
	return normalise(v)
}

func (c *classifier) loadIndex(r io.Reader) error {
	if err := binary.Read(r, binary.LittleEndian, &c.mean); err != nil {
		return err
	}
	for _, route := range []string{"llm", "home", "yandex"} {
		var size uint32
		if err := binary.Read(r, binary.LittleEndian, &size); err != nil || size == 0 || size > 1000 {
			return errors.New("invalid index")
		}
		for range size {
			p := prototype{route: route}
			if err := binary.Read(r, binary.LittleEndian, &p.embedding); err != nil {
				return err
			}
			c.examples = append(c.examples, p)
		}
	}
	return nil
}
func openClassifier(root string) (*classifier, error) {
	m, err := loadEncoder(root)
	if err != nil {
		return nil, err
	}
	file, err := os.Open(filepath.Join(root, "index.bin"))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	c := &classifier{encoder: m}
	if err = c.loadIndex(file); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *classifier) classify(text string, commands map[string]string) classification {
	skip := classification{Route: "unknown"}
	if len(text) > 2048 || len(commands) > 32 {
		return skip
	}
	ids := c.tokenize(strings.ToLower(text))
	if ids == nil {
		return skip
	}
	v := c.center(c.embed(ids))
	type label struct{ route, command string }
	scores := make(map[label]float32)
	for _, p := range c.examples {
		k := label{route: p.route}
		scores[k] = max(scores[k], dot(v[:], p.embedding[:]))
	}
	// Refresh only changed command embeddings, without retaining user utterances.
	next := make(map[string]vector, len(commands))
	for id, desc := range commands {
		desc = strings.ToLower(strings.TrimSpace(desc))
		if len(desc) > 2048 {
			return skip
		}
		key, ok := c.commands[desc]
		if !ok {
			tokens := c.tokenize(desc)
			if tokens == nil {
				return skip
			}
			key = c.center(c.embed(tokens))
		}
		next[desc] = key
		scores[label{"command", id}] = dot(v[:], key[:])
	}
	c.commands = next
	var best label
	var first, second float32
	for key, s := range scores {
		if s > first {
			second, first = first, s
			best = key
		} else if s > second {
			second = s
		}
	}
	if first < 0.35 || first-second < 0.025 {
		return skip
	}
	// This is a similarity/margin score, not a calibrated probability.
	confidence := min(1.0, float64(first)+0.5*float64(first-second))
	return classification{best.route, best.command, confidence}
}

type request struct {
	Method   string            `json:"method"`
	Text     string            `json:"text"`
	Commands map[string]string `json:"commands"`
}
type response struct {
	Status         map[string]string `json:"status"`
	Classification *classification   `json:"classification,omitempty"`
	Error          string            `json:"error,omitempty"`
}

func serve(in io.Reader, out io.Writer, root string) error {
	scan := bufio.NewScanner(in)
	scan.Buffer(make([]byte, 4096), 1<<20)
	send := json.NewEncoder(out)
	var c *classifier
	for scan.Scan() {
		var req request
		var res response
		if err := json.Unmarshal(scan.Bytes(), &req); err != nil {
			return err
		}
		switch req.Method {
		case "start":
			if c == nil {
				var err error
				c, err = openClassifier(root)
				if err != nil {
					res.Error = "Не удалось загрузить модель RuBERT."
				}
			}
		case "classifier.classify":
			if c == nil {
				res.Error = "Сначала запустите RuBERT."
			} else {
				d := c.classify(req.Text, req.Commands)
				res.Classification = &d
			}
		case "status":
		case "stop":
			c = nil
		default:
			res.Error = "Неизвестный метод."
		}
		state := "stopped"
		if c != nil {
			state = "running"
		}
		res.Status = map[string]string{"state": state}
		if err := send.Encode(res); err != nil {
			return err
		}
		if req.Method == "stop" {
			return nil
		}
	}
	return scan.Err()
}

func main() {
	if len(os.Args) == 3 && os.Args[1] == "-index" {
		if err := buildIndex(os.Args[2]); err != nil {
			panic(err)
		}
		return
	}
	if err := serve(os.Stdin, os.Stdout, os.Getenv("QUASAR_PLUGIN_ROOT")); err != nil {
		os.Exit(1)
	}
}
