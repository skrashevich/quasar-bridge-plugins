// ytm-alice-player for a Platform API output. Keep the upstream stdin/stdout
// protocol and the one-use URL. Authentication and queue stay in ytm-alice.
package main

import (
	"bufio"
	"encoding/json/v2"
	"fmt"
	"net"
	"os"
	"regexp"
	"time"
)

func main() {
	if len(os.Args) != 2 || !regexp.MustCompile(`^http://127\.0\.0\.1:18883/audio/[0-9a-f]{32}$`).MatchString(os.Args[1]) || !run(os.Args[1]) {
		fmt.Println(`{"event":"error"}`)
		os.Exit(1)
	}
}
func run(raw string) bool {
	c, err := net.DialTimeout("unix", os.Getenv("QUASAR_PLAYER_SOCKET"), time.Second)
	if err != nil {
		return false
	}
	defer c.Close()
	if _, err = fmt.Fprintf(c, "{\"command\":\"play\",\"url\":%q}\n", raw); err != nil {
		return false
	}
	go func() {
		in := bufio.NewScanner(os.Stdin)
		for in.Scan() {
			switch in.Text() {
			case "resume", "pause":
				if _, err := fmt.Fprintf(c, "{\"command\":%q}\n", in.Text()); err != nil {
					c.Close()
					return
				}
			case "stop":
				c.Close()
				return
			}
		}
		c.Close()
	}()
	out := bufio.NewScanner(c)
	for out.Scan() {
		var e struct {
			Event    string `json:"event"`
			Position int64  `json:"position_ms"`
		}
		if json.Unmarshal(out.Bytes(), &e) != nil {
			return false
		}
		switch e.Event {
		case "started", "resumed":
			fmt.Println(`{"event":"playing"}`)
		case "paused":
			fmt.Println(`{"event":"paused"}`)
		case "position":
			fmt.Printf("{\"event\":\"position\",\"position_ms\":%d}\n", e.Position)
		case "finished":
			fmt.Println(`{"event":"eos"}`)
			return true
		case "stopped":
			fmt.Println(`{"event":"stopped"}`)
			return true
		case "failed":
			return false
		}
	}
	return false
}
