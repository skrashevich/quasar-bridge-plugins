package main

import (
	"context"
	"crypto/md5" // Subsonic 1.13 token authentication.
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
)

type config struct {
	ServiceName    string `json:"service_name"`
	ServiceAliases string `json:"service_aliases"`
	QuerySuffixes  string `json:"query_suffixes"`
	Server         string `json:"server_url"`
	User           string `json:"username"`
	Password       string `json:"password"`
	Limit          int    `json:"queue_limit"`
}

type client struct {
	cfg  config
	base *url.URL
	http *http.Client
}

var (
	errConfig   = errors.New("Укажите адрес сервера, логин и пароль Subsonic в настройках расширения.")
	errLogin    = errors.New("Сервер отклонил вход. Проверьте логин и пароль приложения Subsonic.")
	errNetwork  = errors.New("Не удалось подключиться к Subsonic. Проверьте адрес сервера и соединение.")
	errResponse = errors.New("Сервер не вернул ожидаемый ответ Subsonic. Проверьте адрес и версию API.")
	errEmpty    = errors.New("В Subsonic нет подходящих треков для воспроизведения.")
)

func newClient(cfg config) (*client, error) {
	cfg.User = strings.TrimSpace(cfg.User)
	u, err := url.Parse(strings.TrimSpace(cfg.Server))
	if err != nil || u.Hostname() == "" || u.Scheme != "https" && u.Scheme != "http" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || cfg.User == "" || cfg.Password == "" {
		return nil, errConfig
	}
	if cfg.Limit < 1 || cfg.Limit > 100 {
		return nil, errors.New("Укажите длину очереди от 1 до 100.")
	}
	if !strings.HasSuffix(strings.TrimRight(u.Path, "/"), "/rest") {
		u = u.JoinPath("rest")
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 30 * time.Second
	tr.MaxConnsPerHost = 6
	return &client{cfg: cfg, base: u, http: &http.Client{
		Transport: tr,
		// Avoid sending a signed URL (also as Referer) to another origin.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 3 || req.URL.Scheme != u.Scheme || req.URL.Host != u.Host || req.URL.User != nil {
				return http.ErrUseLastResponse
			}
			req.Header.Del("Referer")
			return nil
		},
	}}, nil
}

// One fresh salt per request, including retries, range reads and artwork.
// Never return a transport error containing the signed URL to Bridge.
func (c *client) open(ctx context.Context, method, endpoint string, args url.Values, byteRange string) (*http.Response, error) {
	u := c.base.JoinPath(endpoint + ".view")
	salt := rand.Text()
	token := md5.Sum([]byte(c.cfg.Password + salt))
	q := url.Values{"c": {"quasar-bridge"}, "v": {"1.13.0"}, "f": {"xml"}, "u": {c.cfg.User}, "s": {salt}, "t": {hex.EncodeToString(token[:])}}
	for k, v := range args {
		q[k] = v
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return nil, errConfig
	}
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, errNetwork
	}
	return resp, nil
}

type item struct {
	ID   string `xml:"id,attr"`
	Name string `xml:"name,attr"`
}

type song struct {
	ID      string  `xml:"id,attr"`
	Title   string  `xml:"title,attr"`
	Artist  string  `xml:"artist,attr"`
	Cover   string  `xml:"coverArt,attr"`
	Seconds float64 `xml:"duration,attr"`
	Video   bool    `xml:"isVideo,attr"`
}

func (s song) duration() int64 { return int64(s.Seconds * 1000) }

func (s song) name() string {
	if s.Artist == "" {
		return s.Title
	}
	return s.Artist + " — " + s.Title
}

type envelope struct {
	XMLName xml.Name `xml:"subsonic-response"`
	Status  string   `xml:"status,attr"`
	Version string   `xml:"version,attr"`
	Error   struct {
		Code int `xml:"code,attr"`
	} `xml:"error"`
	Search struct {
		Artists []item `xml:"artist"`
		Albums  []item `xml:"album"`
		Songs   []song `xml:"song"`
	} `xml:"searchResult3"`
	Albums    []item `xml:"artist>album"`
	Album     []song `xml:"album>song"`
	Playlists []item `xml:"playlists>playlist"`
	Playlist  []song `xml:"playlist>entry"`
	Random    []song `xml:"randomSongs>song"`
	Starred   []song `xml:"starred2>song"`
}

func (c *client) call(ctx context.Context, endpoint string, args url.Values) (envelope, error) {
	var data envelope
	r, err := c.open(ctx, http.MethodGet, endpoint, args, "")
	if err != nil {
		return data, err
	}
	defer r.Body.Close()
	if r.StatusCode == 401 || r.StatusCode == 403 {
		return data, errLogin
	}
	if r.StatusCode != 200 || xml.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&data) != nil {
		return envelope{}, errResponse
	}
	if data.Status != "ok" {
		switch data.Error.Code {
		case 40, 41:
			return data, errLogin
		case 50:
			return data, errors.New("У аккаунта Subsonic нет прав на это действие.")
		case 70:
			return data, errEmpty
		}
		return data, errResponse
	}
	return data, nil
}

func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return ' '
		}
		return r
	}, s)
	runes := []rune(strings.Join(strings.Fields(s), " "))
	return string(runes[:min(100, len(runes))])
}

func playable(songs []song, limit int) []song {
	var out []song
	for _, s := range songs {
		s.Title, s.Artist = clean(s.Title), clean(s.Artist)
		if s.ID == "" || s.Title == "" || s.Video || s.duration() < 1 || s.duration() > 86400000 {
			continue
		}
		out = append(out, s)
		if len(out) == limit {
			break
		}
	}
	return out
}

func best(items []item, query string) string {
	var first string
	for _, it := range items {
		if it.ID == "" {
			continue
		}
		if strings.EqualFold(clean(it.Name), query) {
			return it.ID
		}
		if first == "" {
			first = it.ID
		}
	}
	return first
}

func (c *client) search(ctx context.Context, kind, query string, limit int) ([]song, error) {
	if query == "" {
		return nil, errors.New("Уточните, что найти в Subsonic.")
	}
	data, err := c.call(ctx, "search3", url.Values{"query": {query}, "artistCount": {"5"}, "albumCount": {"5"}, "songCount": {strconv.Itoa(limit)}})
	if err != nil {
		return nil, err
	}
	// Some servers return only an artist or album for an unqualified
	// search. Explicit track queries never expand into a collection.
	if kind == "" {
		if tracks := playable(data.Search.Songs, limit); len(tracks) > 0 {
			return tracks, nil
		}
		if len(data.Search.Artists) > 0 {
			kind = "artist"
		} else {
			kind = "album"
		}
	}
	switch kind {
	case "album":
		return c.album(ctx, best(data.Search.Albums, query), limit)
	case "artist":
		id := best(data.Search.Artists, query)
		if id == "" {
			return nil, errEmpty
		}
		a, err := c.call(ctx, "getArtist", url.Values{"id": {id}})
		if err != nil {
			return nil, err
		}
		// Bound the number of round trips even for a very large discography.
		var songs []song
		for _, album := range a.Albums[:min(4, len(a.Albums))] {
			tracks, err := c.album(ctx, album.ID, limit-len(songs))
			if errors.Is(err, errEmpty) {
				continue
			}
			if err != nil {
				if len(songs) > 0 {
					break
				}
				return nil, err
			}
			songs = append(songs, tracks...)
			if len(songs) == limit {
				break
			}
		}
		return songs, nil
	default:
		return playable(data.Search.Songs, limit), nil
	}
}

func (c *client) album(ctx context.Context, id string, limit int) ([]song, error) {
	if id == "" {
		return nil, errEmpty
	}
	data, err := c.call(ctx, "getAlbum", url.Values{"id": {id}})
	if err != nil {
		return nil, err
	}
	return playable(data.Album, limit), nil
}

func (c *client) tracks(ctx context.Context, kind, query string, limit int) ([]song, error) {
	switch kind {
	case "random":
		data, err := c.call(ctx, "getRandomSongs", url.Values{"size": {strconv.Itoa(limit)}})
		if err != nil {
			return nil, err
		}
		return playable(data.Random, limit), nil
	case "starred":
		data, err := c.call(ctx, "getStarred2", nil)
		if err != nil {
			return nil, err
		}
		return playable(data.Starred, limit), nil
	case "playlist":
		data, err := c.call(ctx, "getPlaylists", nil)
		if err != nil {
			return nil, err
		}
		for _, list := range data.Playlists {
			if list.ID != "" && strings.EqualFold(clean(list.Name), query) {
				d, err := c.call(ctx, "getPlaylist", url.Values{"id": {list.ID}})
				if err != nil {
					return nil, err
				}
				return playable(d.Playlist, limit), nil
			}
		}
		return nil, errors.New("Плейлист с таким названием не найден в Subsonic.")
	default:
		return c.search(ctx, kind, query, limit)
	}
}
