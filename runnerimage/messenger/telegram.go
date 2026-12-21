package messenger

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Telegram's Bot API, the four methods the role uses: getMe to learn the
// bot, getUpdates as a long poll for the messages sent to it, sendMessage
// and sendChatAction to answer. The bot's token is part of every request's
// path, so no error this file returns repeats a request's address.

// telegramMaxDownload is the largest file a bot downloads.
const telegramMaxDownload = 20 << 20

// TelegramAPI is the Bot API's address.
const TelegramAPI = "https://api.telegram.org"

// telegramPoll is how long one getUpdates waits for a message; the
// request's own deadline is longer by telegramSlack, so a connection that
// went quiet is given up on and opened again. A variable so a test need not
// wait.
var (
	telegramPoll  = 50 * time.Second
	telegramSlack = 15 * time.Second
)

// telegramCallTimeout bounds every request but the long poll.
const telegramCallTimeout = 30 * time.Second

// maxTelegramAnswer bounds what the role reads of one answer.
const maxTelegramAnswer = 8 << 20

// telegram is one bot's client.
type telegram struct {
	base   string
	token  string
	poll   time.Duration
	client *http.Client
	// offset is the update after the last one passed on.
	offset int64
}

// newTelegram is a client for the bot whose token is token, reaching base
// through proxy (an http:// CONNECT proxy, or "" for none).
func newTelegram(base, token, proxy string) (*telegram, error) {
	poll := telegramPoll
	c, err := newHTTPClient(proxy, poll+telegramSlack)
	if err != nil {
		return nil, err
	}
	return &telegram{base: strings.TrimRight(base, "/"), token: token, poll: poll, client: c}, nil
}

// TelegramError is the Bot API's refusal of a request.
type TelegramError struct {
	Method      string
	Code        int
	Description string
	RetryAfter  int
}

func (e *TelegramError) Error() string {
	return fmt.Sprintf("Telegram refused %s (%d): %s", e.Method, e.Code, e.Description)
}

func (e *TelegramError) retryAfter() time.Duration {
	return time.Duration(e.RetryAfter) * time.Second
}

// TokenRefused begins the error of a credential the service does not know,
// in the role's state and in Serve's error alike.
const TokenRefused = "the service refused the account's credential"

// errTokenRefused is a credential the service does not take; each kind's
// refusal wraps it with why.
var errTokenRefused = errors.New(TokenRefused)

// refused is errTokenRefused, with why.
func refused(why string) error { return fmt.Errorf("%w: %s", errTokenRefused, why) }

// errTelegramRefused says Telegram does not know the bot's token.
var errTelegramRefused = refused("Telegram does not know the bot's token, which was revoked or is not a bot token from BotFather")

type telegramAnswer struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	ErrorCode   int             `json:"error_code"`
	Description string          `json:"description"`
	Parameters  struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

// call posts params to method and decodes its result into out.
func (t *telegram) call(ctx context.Context, method string, params, out any, timeout time.Duration) error {
	body, err := json.Marshal(params)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.base+"/bot"+t.token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%s: the request could not be made", method)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.client.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %s", method, t.scrub(transportError(err)))
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxTelegramAnswer))
	if err != nil {
		return fmt.Errorf("%s: reading the answer: %s", method, t.scrub(err.Error()))
	}
	var a telegramAnswer
	if err := json.Unmarshal(b, &a); err != nil {
		return fmt.Errorf("%s: Telegram answered HTTP %d with something that is not the Bot API's", method, resp.StatusCode)
	}
	if !a.OK {
		if a.ErrorCode == http.StatusUnauthorized || a.ErrorCode == http.StatusNotFound {
			return errTelegramRefused
		}
		return &TelegramError{Method: method, Code: a.ErrorCode, Description: t.scrub(a.Description), RetryAfter: a.Parameters.RetryAfter}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(a.Result, out); err != nil {
		return fmt.Errorf("%s: Telegram's result could not be read", method)
	}
	return nil
}

// transportError is a request's error without the request's address.
func transportError(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return err.Error()
}

// scrub takes the token out of text.
func (t *telegram) scrub(text string) string {
	if t.token == "" {
		return text
	}
	return strings.ReplaceAll(text, t.token, "[the bot's token]")
}

type telegramUser struct {
	ID        int64  `json:"id"`
	IsBot     bool   `json:"is_bot"`
	FirstName string `json:"first_name"`
	Username  string `json:"username"`
}

type telegramChat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

type telegramFile struct {
	FileID   string `json:"file_id"`
	FileSize int64  `json:"file_size"`
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
}

type telegramMessage struct {
	MessageID int64          `json:"message_id"`
	From      *telegramUser  `json:"from"`
	Chat      telegramChat   `json:"chat"`
	Date      int64          `json:"date"`
	Text      string         `json:"text"`
	Caption   string         `json:"caption"`
	Photo     []telegramFile `json:"photo"`
	Document  *telegramFile  `json:"document"`
	Voice     *telegramFile  `json:"voice"`
	Audio     *telegramFile  `json:"audio"`
	Video     *telegramFile  `json:"video"`
	VideoNote *telegramFile  `json:"video_note"`
	Animation *telegramFile  `json:"animation"`
}

// files are the files a message carries: the largest size of its photo that
// the role takes (a photo comes in several sizes, in order), and its
// document, voice note, audio, video, video note or animation.
func (m telegramMessage) files(max int64) []fileRef {
	var out []fileRef
	if len(m.Photo) > 0 {
		pick := m.Photo[0]
		for _, p := range m.Photo {
			if p.FileSize <= max && (pick.FileSize > max || p.FileSize >= pick.FileSize) {
				pick = p
			}
		}
		out = append(out, fileRef{kind: FileKindImage, name: "photo-" + id(m.MessageID) + ".jpg", mime: "image/jpeg", size: pick.FileSize, id: pick.FileID})
	}
	add := func(f *telegramFile, service, stem, ext string) {
		if f == nil || f.FileID == "" {
			return
		}
		name, mt := f.FileName, f.MimeType
		if name == "" {
			if e := extFor(mt); e != "" {
				ext = e
			}
			name = stem + "-" + id(m.MessageID) + ext
		}
		out = append(out, fileRef{kind: fileKindOf(mt, service), name: name, mime: mt, size: f.FileSize, id: f.FileID})
	}
	add(m.Document, "", "file", ".bin")
	add(m.Voice, FileKindVoice, "voice", ".ogg")
	add(m.Audio, "", "audio", ".mp3")
	add(m.Video, "", "video", ".mp4")
	add(m.VideoNote, "", "video-note", ".mp4")
	add(m.Animation, "", "animation", ".mp4")
	return out
}

type telegramUpdate struct {
	UpdateID int64            `json:"update_id"`
	Message  *telegramMessage `json:"message"`
}

// getMe is the bot itself.
func (t *telegram) getMe(ctx context.Context) (telegramUser, error) {
	var u telegramUser
	err := t.call(ctx, "getMe", struct{}{}, &u, telegramCallTimeout)
	return u, err
}

// getUpdates waits up to telegramPoll for the messages after offset.
func (t *telegram) getUpdates(ctx context.Context, offset int64) ([]telegramUpdate, error) {
	var us []telegramUpdate
	params := map[string]any{"timeout": int(t.poll / time.Second), "allowed_updates": []string{"message"}}
	if offset != 0 {
		params["offset"] = offset
	}
	err := t.call(ctx, "getUpdates", params, &us, t.poll+telegramSlack)
	return us, err
}

// sendMessage sends text to chat, as Telegram's HTML when isHTML.
func (t *telegram) sendMessage(ctx context.Context, chat, text string, isHTML bool) error {
	params := map[string]any{"chat_id": chat, "text": text, "link_preview_options": map[string]bool{"is_disabled": true}}
	if isHTML {
		params["parse_mode"] = "HTML"
	}
	return t.call(ctx, "sendMessage", params, nil, telegramCallTimeout)
}

// sendTyping shows chat that the bot is typing, for five seconds or until
// it sends.
func (t *telegram) sendTyping(ctx context.Context, chat string) error {
	return t.call(ctx, "sendChatAction", map[string]string{"chat_id": chat, "action": "typing"}, nil, telegramCallTimeout)
}

// unparsable says Telegram could not read a message's HTML.
func unparsable(err error) bool {
	var te *TelegramError
	return errors.As(err, &te) && te.Code == http.StatusBadRequest && strings.Contains(strings.ToLower(te.Description), "parse")
}

func id(n int64) string { return strconv.FormatInt(n, 10) }

// The client: getMe to connect, a long poll of getUpdates to listen, and
// sendMessage and sendChatAction to answer.

func (t *telegram) connect(ctx context.Context) (Ready, error) {
	me, err := t.getMe(ctx)
	if err != nil {
		return Ready{}, err
	}
	name := me.FirstName
	if me.Username != "" {
		name = "@" + me.Username
	}
	return Ready{Account: id(me.ID), Name: name}, nil
}

func (t *telegram) listen(ctx context.Context, r *role) error {
	for ctx.Err() == nil {
		us, err := t.getUpdates(ctx, t.offset)
		if err != nil {
			var te *TelegramError
			if errors.As(err, &te) && te.Code == http.StatusConflict {
				return fmt.Errorf("another program is reading this bot's messages (a second copy of this agent, or a webhook set on the bot): %w", err)
			}
			return err
		}
		r.up()
		for _, u := range us {
			if u.UpdateID >= t.offset {
				t.offset = u.UpdateID + 1
			}
			if m := u.Message; m != nil {
				msg := message{id: m.MessageID, chat: id(m.Chat.ID), direct: m.Chat.Type == "private" && m.From != nil, text: m.Text, files: m.files(telegramMaxDownload)}
				if msg.text == "" {
					msg.text = m.Caption
				}
				if m.From != nil {
					msg.sender, msg.bot = id(m.From.ID), m.From.IsBot
				}
				if m.Date > 0 {
					msg.at = time.Unix(m.Date, 0)
				}
				if cmd := strings.Fields(m.Text); len(cmd) > 0 && (cmd[0] == "/start" || strings.HasPrefix(cmd[0], "/start@")) {
					msg.command = true
				}
				r.pass(msg)
			}
		}
	}
	return ctx.Err()
}

// send sends a part as Telegram's HTML, plain where Telegram cannot parse
// its HTML.
func (t *telegram) send(ctx context.Context, chat string, p Part) error {
	err := t.sendMessage(ctx, chat, p.Rich, true)
	if unparsable(err) {
		err = t.sendMessage(ctx, chat, p.Plain, false)
	}
	return err
}

func (t *telegram) typing(ctx context.Context, chat string) error { return t.sendTyping(ctx, chat) }

// fetch opens a file through getFile, which names where Telegram keeps it.
func (t *telegram) fetch(ctx context.Context, f fileRef) (io.ReadCloser, error) {
	var got struct {
		FilePath string `json:"file_path"`
	}
	if err := t.call(ctx, "getFile", map[string]string{"file_id": f.id}, &got, telegramCallTimeout); err != nil {
		return nil, err
	}
	if got.FilePath == "" || strings.Contains(got.FilePath, "..") {
		return nil, errors.New("getFile: Telegram named no file to download")
	}
	body, _, err := openGet(ctx, t.client, t.base+"/file/bot"+t.token+"/"+got.FilePath, "", "downloading a file", t.scrub)
	return body, err
}

// maxTelegramCaption is the most characters a file's caption holds.
const maxTelegramCaption = 1024

// sendFile sends the file as a document, which keeps its bytes as they are.
func (t *telegram) sendFile(ctx context.Context, chat string, f outFile) error {
	fields := []formPart{{"chat_id", chat}}
	if c := truncateRunes(f.caption, maxTelegramCaption); c != "" {
		fields = append(fields, formPart{"caption", c})
	}
	a, err := doMultipart(ctx, t.client, t.base+"/bot"+t.token+"/sendDocument", "", fields, formFile{"document", f.name, f.mime}, f.data, "sendDocument", t.scrub)
	if err != nil {
		return err
	}
	var res telegramAnswer
	if err := json.Unmarshal(a.body, &res); err != nil {
		return fmt.Errorf("sendDocument: Telegram answered HTTP %d with something that is not the Bot API's", a.status)
	}
	if !res.OK {
		if res.ErrorCode == http.StatusUnauthorized || res.ErrorCode == http.StatusNotFound {
			return errTelegramRefused
		}
		return &TelegramError{Method: "sendDocument", Code: res.ErrorCode, Description: t.scrub(res.Description), RetryAfter: res.Parameters.RetryAfter}
	}
	return nil
}

// truncateRunes is s cut to n runes.
func truncateRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
