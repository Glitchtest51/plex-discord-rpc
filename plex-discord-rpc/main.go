package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"plex-discord-rpc/discordrpc"
	"plex-discord-rpc/mpvipc"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	largeImageKey  = "logo"
	largeImageText = "Plex"

	imagePlay  = "play"
	imagePause = "pause"
	imageIdle  = "stop"

	pollInterval  = time.Second
	retryInterval = 500 * time.Millisecond
)

var (
	globalLitterboxURL string
	globalSourceURL    string
	globalExp          time.Time
)

type plexMediaItem struct {
	URL      string `json:"url"`
	Type     string `json:"type"`
	Decision struct {
		MetadataItem struct {
			Title            string `json:"title"`
			ServerEntityID   string `json:"serverEntityID"`
			Guid             string `json:"guid"`
			GrandparentGuid  string `json:"grandparentGuid"`
			ParentGuid       string `json:"parentGuid"`
			Thumb            string `json:"thumb"`
			Index            int    `json:"index"`
			Type             string `json:"type"`
			IsAdult          bool   `json:"isAdult"`
			GrandparentTitle string `json:"grandparentTitle"`
			GrandparentThumb string `json:"grandparentThumb"`
			ParentThumb      string `json:"parentThumb"`
			ParentIndex      int    `json:"parentIndex"`
		} `json:"metadataItem"`
	} `json:"decision"`
}

type mediaInfo struct {
	title       string
	contentType string
	mediaType   string
	showTitle   string
	showSeason  int
	showEpisode int
	thumbURL    string
	paused      bool
	idle        bool
	timePos     float64
	duration    float64
}

type plexResource struct {
	Name             string `json:"name"`
	ClientIdentifier string `json:"clientIdentifier"`
	AccessToken      string `json:"accessToken"`
	Provides         string `json:"provides"`
	Connections      []struct {
		URI   string `json:"uri"`
		Local bool   `json:"local"`
		Relay bool   `json:"relay"`
	} `json:"connections"`
}

type plexMetadataResponse struct {
	MediaContainer struct {
		Metadata []struct {
			Thumb string `json:"thumb"`
		} `json:"Metadata"`
	} `json:"MediaContainer"`
}

var (
	client   *mpvipc.Client
	presence *discordrpc.Presence

	thumbURLCache = make(map[string]cachedThumb)
	thumbCacheMux sync.Mutex
	httpClient    = &http.Client{Timeout: 5 * time.Second}
)

type cachedThumb struct {
	url    string
	expiry time.Time
}

func getPublicThumbURL(guid string, plexUAT string, plexClientID string) string {
	if plexUAT == "" || !strings.HasPrefix(guid, "plex://") {
		return ""
	}

	cacheKey := guid
	now := time.Now()
	thumbCacheMux.Lock()
	pruneExpiredThumbCache(now)
	if cached, ok := thumbURLCache[cacheKey]; ok && now.Before(cached.expiry) {
		thumbCacheMux.Unlock()
		return cached.url
	}
	thumbCacheMux.Unlock()

	parts := strings.Split(guid, "/")
	if len(parts) < 3 {
		return ""
	}
	id := parts[len(parts)-1]

	req, e := http.NewRequest("GET", "https://metadata.provider.plex.tv/library/metadata/"+id, nil)
	if e != nil {
		return ""
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Plex-Product", largeImageText)
	req.Header.Set("X-Plex-Token", plexUAT)
	req.Header.Set("X-Plex-Client-Identifier", plexClientID)

	res, e := httpClient.Do(req)
	if e != nil {
		return ""
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return ""
	}

	var metadata plexMetadataResponse
	if e = json.NewDecoder(res.Body).Decode(&metadata); e != nil {
		return ""
	}

	if len(metadata.MediaContainer.Metadata) > 0 {
		thumb := metadata.MediaContainer.Metadata[0].Thumb
		thumbURL := ""
		if strings.HasPrefix(thumb, "http") {
			thumbURL = thumb
		} else if strings.HasPrefix(thumb, "/") {
			thumbURL = "https://metadata-static.plex.tv" + thumb
		}
		if thumbURL != "" {
			thumbCacheMux.Lock()
			thumbURLCache[cacheKey] = cachedThumb{
				url:    thumbURL,
				expiry: time.Now().Add(10 * time.Minute),
			}
			thumbCacheMux.Unlock()
			return thumbURL
		}
	}
	return ""
}

func getMediaServerToken(media plexMediaItem, plexUAT string, plexClientID string, host string) string {
	playbackURL, err := url.Parse(media.URL)
	if err == nil && playbackURL.Host == host {
		token := playbackURL.Query().Get("X-Plex-Token")
		if token != "" {
			return token
		}
	}
	if plexUAT == "" {
		return ""
	}

	req, e := http.NewRequest("GET", "https://clients.plex.tv/api/v2/resources?includeHttps=1", nil)
	if e != nil {
		return ""
	}

	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Plex-Product", largeImageText)
	req.Header.Set("X-Plex-Token", plexUAT)
	req.Header.Set("X-Plex-Client-Identifier", plexClientID)

	res, e := http.DefaultClient.Do(req)
	if e != nil {
		return ""
	}

	defer res.Body.Close()

	var response []plexResource
	e = json.NewDecoder(res.Body).Decode(&response)
	if e != nil {
		return ""
	}

	var token = ""
	for i := range response {
		if strings.Contains(response[i].Provides, "server") {
			if strings.Contains(media.Decision.MetadataItem.ServerEntityID, response[i].ClientIdentifier) {
				token = response[i].AccessToken
				break
			}

			for _, c := range response[i].Connections {
				u, _ := url.Parse(c.URI)
				if u.Host == host {
					token = response[i].AccessToken
					break
				}
			}

			if token != "" {
				break
			}
		}
	}
	return token
}

func UploadToLitterbox(imageURL string, timeOption string) (string, time.Time, error) {
	resp, err := http.Get(imageURL)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to download image: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("failed to download image: status %d", resp.StatusCode)
	}

	imageData, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to read image: %w", err)
	}

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	_ = writer.WriteField("reqtype", "fileupload")
	_ = writer.WriteField("time", timeOption)

	part, err := writer.CreateFormFile("fileToUpload", "upload.png")
	if err != nil {
		return "", time.Time{}, err
	}
	if _, err = part.Write(imageData); err != nil {
		return "", time.Time{}, err
	}

	writer.Close()

	uploadResp, err := http.Post("https://litterbox.catbox.moe/resources/internals/api.php", writer.FormDataContentType(), body)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to upload image: %w", err)
	}
	defer uploadResp.Body.Close()

	if uploadResp.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("upload failed: status %d", uploadResp.StatusCode)
	}

	uploadedURLBytes, err := io.ReadAll(uploadResp.Body)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to read upload response: %w", err)
	}
	uploadedURL := string(uploadedURLBytes)

	var duration time.Duration
	switch timeOption {
	case "1h":
		duration = time.Hour
	case "12h":
		duration = 12 * time.Hour
	case "24h":
		duration = 24 * time.Hour
	case "72h":
		duration = 72 * time.Hour
	default:
		return "", time.Time{}, fmt.Errorf("invalid time option: %s", timeOption)
	}
	expiration := time.Now().Add(duration)

	return uploadedURL, expiration, nil
}

func pruneExpiredThumbCache(now time.Time) {
	for key, entry := range thumbURLCache {
		if entry.expiry.Before(now) {
			delete(thumbURLCache, key)
		}
	}
}

func getMediaInfo() (info mediaInfo, err error) {
	// funcs
	getString := func(key string) (prop string) {
		prop, err = client.GetPropertyString(key)
		if err != nil {
			log.Println("GetPropertyString error:", err)
			return ""
		}
		return
	}
	getProperty := func(key string) (prop interface{}) {
		prop, err = client.GetProperty(key)
		if err != nil {
			log.Println("GetProperty error:", err)
			return nil
		}
		return
	}

	// mpv properties
	property := getProperty("pause")
	if property != nil {
		if b, ok := property.(bool); ok {
			info.paused = b
		}
	}

	property = getProperty("time-pos")
	if property != nil {
		switch val := property.(type) {
		case float64:
			info.timePos = val
		case int:
			info.timePos = float64(val)
		case string:
			float, err := strconv.ParseFloat(val, 64)
			if err == nil {
				info.timePos = float
			}
		}
	}

	property = getProperty("idle-active")
	if property != nil {
		if b, ok := property.(bool); ok {
			info.idle = b
		}
	}

	property = getProperty("duration")
	if property != nil {
		switch val := property.(type) {
		case float64:
			info.duration = val
		case int:
			info.duration = float64(val)
		case string:
			float, err := strconv.ParseFloat(val, 64)
			if err == nil {
				info.duration = float
			}
		}
	}

	// plex
	var media plexMediaItem
	plexUAT := strings.Trim(getString("user-data/plex/user-access-token"), "\"")
	if err != nil && err.Error() != "property not found" && err.Error() != "property unavailable" {
		return
	}
	plexClientID := strings.Trim(getString("user-data/plex/client-id"), "\"")
	if err != nil {
		return
	}
	mediaString := getString("user-data/plex/playing-media")
	if err != nil {
		return
	}
	if mediaString == "" {
		info.idle = true
		return
	}
	err = json.Unmarshal([]byte(mediaString), &media)
	if err != nil {
		return
	}
	if media == (plexMediaItem{}) {
		info.idle = true
		return
	}
	metadataItem := media.Decision.MetadataItem

	info.contentType = media.Type
	info.mediaType = metadataItem.Type
	switch metadataItem.Type {
	case "episode":
		info.title = metadataItem.GrandparentTitle
		info.showSeason = metadataItem.ParentIndex
		info.showEpisode = metadataItem.Index
		info.showTitle = metadataItem.Title
	case "movie":
		info.title = metadataItem.Title
	default:
		info.title = metadataItem.Title
	}

	if media.URL != "" && plexClientID != "" && !metadataItem.IsAdult {
		// Public Plex Artwork
		var thumbPath string
		var lookupGuid string

		switch metadataItem.Type {
		case "episode":
			if strings.HasPrefix(metadataItem.ParentGuid, "plex://") && metadataItem.ParentThumb != "" {
				thumbPath = metadataItem.ParentThumb
				lookupGuid = metadataItem.ParentGuid
			} else if strings.HasPrefix(metadataItem.GrandparentGuid, "plex://") &&metadataItem.GrandparentThumb != "" {
				thumbPath = metadataItem.GrandparentThumb
				lookupGuid = metadataItem.GrandparentGuid
			} else if metadataItem.ParentThumb != "" {
				thumbPath = metadataItem.ParentThumb
				lookupGuid = metadataItem.ParentGuid
			} else {
				thumbPath = metadataItem.GrandparentThumb
				lookupGuid = metadataItem.GrandparentGuid
			}
		default:
			thumbPath = metadataItem.Thumb
			lookupGuid = metadataItem.Guid
		}

		if thumbPath != "" {
			var publicThumbURL = getPublicThumbURL(lookupGuid, plexUAT, plexClientID)
			if publicThumbURL != "" {
				info.thumbURL = publicThumbURL
			} else {
				// litterbox fallback
				parsed, e := url.Parse(media.URL)
				if e != nil {
					return
				}
				var baseURL = parsed.Scheme + "://" + parsed.Host

				var token = getMediaServerToken(media, plexUAT, plexClientID, parsed.Host)

				var imageURL = ""
				if token != "" {
					token = url.QueryEscape(token)
					switch metadataItem.Type {
					case "episode":
						if metadataItem.ParentThumb != "" {
							imageURL = baseURL + metadataItem.ParentThumb + "?X-Plex-Token=" + token
						} else if metadataItem.GrandparentThumb != "" {
							imageURL = baseURL + metadataItem.GrandparentThumb + "?X-Plex-Token=" + token
						}
					case "movie":
						if metadataItem.Thumb != "" {
							imageURL = baseURL + metadataItem.Thumb + "?X-Plex-Token=" + token
						}
					default:
						if metadataItem.Thumb != "" {
							imageURL = baseURL + metadataItem.Thumb + "?X-Plex-Token=" + token
						}
					}
				}

				if imageURL != "" {
					if imageURL == globalSourceURL && !globalExp.IsZero() && time.Now().Before(globalExp) {
						info.thumbURL = globalLitterboxURL
					} else {
						uploadedURL, expiration, err := UploadToLitterbox(imageURL, "12h")
						if err != nil {
							fmt.Println("Failed to upload to Litterbox:", err)
						} else {
							info.thumbURL = uploadedURL
							globalLitterboxURL = uploadedURL
							globalSourceURL = imageURL
							globalExp = expiration
						}
					}
				}
			}
		}
	}
	return
}

func getActivity() (activity discordrpc.Activity, err error) {
	mediaInfo, err := getMediaInfo()
	if err != nil {
		fmt.Println("getMediaInfo Error:", err)
		return
	}

	activity.Type = 3

	// Idle
	if mediaInfo.idle {
		activity.SmallImageKey = imageIdle
		activity.LargeImageKey = largeImageKey
		activity.LargeImageText = largeImageText
		activity.Details = "Nothing Playing"
		activity.SmallImageText = "Nothing Playing"
		activity.State = ""
		return
	}

	// Large Image
	if mediaInfo.thumbURL != "" {
		activity.LargeImageKey = mediaInfo.thumbURL
	} else {
		activity.LargeImageKey = largeImageKey
	}

	// Details
	if mediaInfo.mediaType == "episode" && mediaInfo.showTitle != "" {
		activity.LargeImageText = mediaInfo.showTitle
		activity.Details = mediaInfo.title
	} else if mediaInfo.mediaType == "movie" && mediaInfo.title != "" {
		activity.LargeImageText = mediaInfo.title
		activity.Details = mediaInfo.title
	} else {
		activity.LargeImageText = largeImageText
		activity.Details = "Nothing Playing"
	}

	// State
	if mediaInfo.mediaType == "episode" && mediaInfo.showTitle != "" {
		activity.State = fmt.Sprintf("S%02dE%02d - %s", mediaInfo.showSeason, mediaInfo.showEpisode, mediaInfo.showTitle)
	} else if mediaInfo.mediaType == "movie" && mediaInfo.title != "" {
		activity.State = ""
	} else {
		activity.State = ""
	}

	// Small Image
	if mediaInfo.paused {
		activity.SmallImageKey = imagePause
		activity.SmallImageText = "Paused"
	} else {
		activity.SmallImageKey = imagePlay
		activity.SmallImageText = "Playing"
	}

	// Timestamps
	if !mediaInfo.paused && mediaInfo.duration > 0 && mediaInfo.timePos >= 0 {
		now := time.Now().UnixMilli()
		startTimePos := now - (int64(mediaInfo.timePos) * 1000)
		duration := startTimePos + (int64(mediaInfo.duration) * 1000)
		activity.Timestamps = &discordrpc.ActivityTimestamps{Start: startTimePos, End: duration}
	}

	return
}

func openClient() {
	err := client.Open(os.Args[1])
	if err != nil {
		log.Fatalln(err)
	}
	log.Println("(mpv-ipc): connected")
}

func openPresence() {
	for range time.Tick(500 * time.Millisecond) {
		if client.IsClosed() {
			return
		}
		err := presence.Open()
		if err == nil {
			break
		}
	}
	log.Println("(discord-rpc): connected")
}

func init() {
	log.SetOutput(os.Stdout)
	log.SetFlags(log.Lmsgprefix)

	client = mpvipc.NewClient()
	presence = discordrpc.NewPresence(os.Args[2])
}

func main() {
	defer func() {
		if !client.IsClosed() {
			err := client.Close()
			if err != nil {
				log.Fatalln(err)
			}
			log.Println("(mpv-ipc): disconnected")
		}
		if !presence.IsClosed() {
			err := presence.Close()
			if err != nil {
				log.Fatalln(err)
			}
			log.Println("(discord-rpc): disconnected")
		}
	}()

	openClient()
	go openPresence()

	for range time.Tick(time.Second) {
		if client.IsClosed() {
			return
		}
		activity, err := getActivity()
		if err != nil {
			if errors.Is(err, syscall.EPIPE) || errors.Is(err, io.EOF) {
				return
			}
			log.Println(err)
			continue
		}
		if !presence.IsClosed() {
			go func(a discordrpc.Activity) {
				err := presence.Update(a)
				if err != nil {
					if errors.Is(err, syscall.EPIPE) {
						err = presence.Close()
						if err != nil {
							log.Fatalln(err)
						}
						log.Println("(discord-rpc): reconnecting...")
						go openPresence()
					} else if !errors.Is(err, io.EOF) {
						log.Println(err)
					}
				}
			}(activity)
		}
	}
}
