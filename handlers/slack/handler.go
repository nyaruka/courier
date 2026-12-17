package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/buger/jsonparser"
	"github.com/nyaruka/courier/v26/core/channels"
	"github.com/nyaruka/courier/v26/core/models"
	"github.com/nyaruka/courier/v26/handlers"
	"github.com/nyaruka/courier/v26/runtime"
	"github.com/nyaruka/courier/v26/utils"
	"github.com/nyaruka/gocommon/svclogs"
	"github.com/nyaruka/gocommon/urns"
)

const (
	apiURL = "https://slack.com/api"

	configBotToken        = "bot_token"
	configUserToken       = "user_token"
	configValidationToken = "verification_token"

	ErrAlreadyPublic         = "already_public"
	ErrPublicVideoNotAllowed = "public_video_not_allowed"
)

func init() {
	channels.RegisterHandler(newHandler)
}

type handler struct {
	handlers.BaseHandler
}

func newHandler(rt *runtime.Runtime, r *channels.Routes) channels.Handler {
	h := &handler{handlers.NewBaseHandler(rt, models.ChannelType("SL"), "Slack", handlers.WithRedactConfigKeys(configBotToken, configUserToken, configValidationToken))}

	r.AddReceive(h, http.MethodPost, "receive", channels.ReceiveKindAny, handlers.JSONPayload(h.receiveAny))
	return h
}

func (h *handler) receiveAny(ctx context.Context, channel *models.Channel, r *http.Request, payload *moPayload, in *channels.Received, clog *models.ChannelLog) error {
	if payload.Type == "url_verification" {
		in.As(channels.ReceiveKindVerify)
	}

	// Slack includes the verification token in every event it sends us
	validationToken := channel.StringConfigForKey(configValidationToken, "")
	if validationToken == "" || !utils.SecretEqual(payload.Token, validationToken) {
		return channels.Unauthenticated(fmt.Errorf("wrong validation token for channel: %s", channel.UUID()))
	}

	if payload.Type == "url_verification" {
		return channels.Reply("text/plain", []byte(payload.Challenge))
	}

	// if event is not a message or is from the bot ignore it
	if payload.Event.Type == "message" && payload.Event.BotID == "" && payload.Event.ChannelType == "im" {
		in.As(channels.ReceiveKindMsg)

		date := time.Unix(int64(payload.EventTime), 0)

		urn, err := urns.New(urns.Slack, payload.Event.User)
		if err != nil {
			return err
		}

		attachmentURLs := make([]string, 0)
		for _, file := range payload.Event.Files {
			fileURL, err := h.resolveFile(ctx, channel, file, clog)
			if err != nil {
				channels.LogRequestError(r, channel, err)
			} else {
				attachmentURLs = append(attachmentURLs, fileURL)
			}
		}

		text := payload.Event.Text
		msg := models.NewIncomingMsg(channel, urn, text, payload.EventID, clog).WithReceivedOn(date)

		for _, attURL := range attachmentURLs {
			msg.WithAttachment(attURL)
		}

		in.Msg(msg)
		return nil
	}
	return channels.Ignore("Ignoring request, no message")
}

func (h *handler) resolveFile(ctx context.Context, channel *models.Channel, file File, clog *models.ChannelLog) (string, error) {
	userToken := channel.StringConfigForKey(configUserToken, "")

	fileApiURL := apiURL + "/files.sharedPublicURL"

	data := strings.NewReader(fmt.Sprintf(`{"file":"%s"}`, file.ID))
	req, err := http.NewRequest(http.MethodPost, fileApiURL, data)
	if err != nil {
		channels.LogRequestError(req, channel, err)
		return "", err
	}
	req.Header.Add("Content-Type", "application/json; charset=utf-8")
	req.Header.Add("Authorization", fmt.Sprintf("Bearer %s", userToken))

	resp, respBody, err := h.RequestHTTP(req, clog)
	if err != nil || resp.StatusCode/100 != 2 {
		return "", errors.New("unable to resolve file")
	}

	var fResponse FileResponse
	if err := json.Unmarshal(respBody, &fResponse); err != nil {
		return "", fmt.Errorf("couldn't unmarshal file response: %v", err)
	}

	currentFile := fResponse.File

	if !fResponse.OK {
		if fResponse.Error != ErrAlreadyPublic {
			if fResponse.Error == ErrPublicVideoNotAllowed {
				return "", fmt.Errorf("public sharing of videos is not available for a free instance of Slack. file id: %s. error: %s", file.ID, fResponse.Error)
			}
			return "", fmt.Errorf("couldn't resolve file for file id: %s. error: %s", file.ID, fResponse.Error)
		}
		currentFile = file
	}

	pubLnkSplited := strings.Split(currentFile.PermalinkPublic, "-")
	pubSecret := pubLnkSplited[len(pubLnkSplited)-1]
	filePath := currentFile.URLPrivateDownload + "?pub_secret=" + pubSecret

	return filePath, nil
}

func (h *handler) Send(ctx context.Context, msg *models.MsgOut, res *channels.SendResult, clog *models.ChannelLog) error {
	botToken := msg.Channel().StringConfigForKey(configBotToken, "")
	if botToken == "" {
		return channels.ErrChannelConfig
	}

	// files are all shared in a single call so a failure can't leave some of them already sent to the contact
	var files []completeUploadFile
	for _, attachment := range msg.Attachments() {
		fileParams, err := h.parseAttachmentToFileParams(msg, attachment, clog)
		if err != nil {
			return err
		}

		fileID, err := h.uploadFile(botToken, fileParams, clog)
		if err != nil {
			return err
		}
		files = append(files, completeUploadFile{ID: fileID})
	}

	if len(files) > 0 {
		if err := h.shareFiles(msg, botToken, files, res, clog); err != nil {
			return err
		}
	}

	if msg.Text() != "" {
		err := h.sendTextMsgPart(msg, botToken, res, clog)
		if err != nil {
			return err
		}
	}

	return nil
}

func (h *handler) sendTextMsgPart(
	msg *models.MsgOut, token string, res *channels.SendResult, clog *models.ChannelLog,
) error {
	sendURL := apiURL + "/chat.postMessage"

	msgPayload := &mtPayload{
		Channel: msg.URN().Path(),
		Text:    msg.Text(),
	}

	body, err := json.Marshal(msgPayload)
	if err != nil {
		return err
	}

	req, err := http.NewRequest(http.MethodPost, sendURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", token))

	_, err = h.callAPI(req, clog)
	res.AddCost(1)
	return err
}

func (h *handler) parseAttachmentToFileParams(msg *models.MsgOut, attachment string, clog *models.ChannelLog) (*FileParams, error) {
	_, attURL := handlers.SplitAttachment(attachment)

	req, err := http.NewRequest(http.MethodGet, attURL, nil)
	if err != nil {
		return nil, fmt.Errorf("error building file request: %w", err)
	}

	resp, respBody, err := h.RequestHTTP(req, clog)
	if err != nil || resp.StatusCode/100 != 2 {
		return nil, errors.New("error fetching attachment")
	}

	filename, err := utils.BasePathForURL(attURL)
	if err != nil {
		return nil, err
	}
	return &FileParams{File: respBody, FileName: filename}, nil
}

// uploadFile uploads a file using Slack's external upload flow and returns its file ID. The file isn't visible to
// anyone until it's shared with shareFiles.
// https://docs.slack.dev/messaging/working-with-files/#uploading_files
func (h *handler) uploadFile(token string, fileParams *FileParams, clog *models.ChannelLog) (string, error) {
	form := url.Values{
		"filename": {fileParams.FileName},
		"length":   {strconv.Itoa(len(fileParams.File))},
	}
	req, err := newFormRequest(apiURL+"/files.getUploadURLExternal", form, token)
	if err != nil {
		return "", err
	}

	respBody, err := h.callAPI(req, clog)
	if err != nil {
		return "", err
	}

	uploadURL, _ := jsonparser.GetString(respBody, "upload_url")
	fileID, _ := jsonparser.GetString(respBody, "file_id")
	if uploadURL == "" || fileID == "" {
		return "", channels.ErrResponseContent
	}

	req, err = http.NewRequest(http.MethodPost, uploadURL, bytes.NewReader(fileParams.File))
	if err != nil {
		return "", fmt.Errorf("error building file upload request: %w", err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")

	resp, _, err := h.RequestHTTP(req, clog)
	if err := handlers.ErrorFromResponse(resp, err); err != nil {
		return "", err
	}

	return fileID, nil
}

// shareFiles completes the upload of the given files, sharing them with the contact
func (h *handler) shareFiles(
	msg *models.MsgOut, token string, files []completeUploadFile, res *channels.SendResult, clog *models.ChannelLog,
) error {
	filesJSON, err := json.Marshal(files)
	if err != nil {
		return err
	}

	// channels accepts user IDs, channel_id doesn't
	form := url.Values{
		"files":    {string(filesJSON)},
		"channels": {msg.URN().Path()},
	}
	req, err := newFormRequest(apiURL+"/files.completeUploadExternal", form, token)
	if err != nil {
		return err
	}

	_, err = h.callAPI(req, clog)
	res.AddCost(len(files))
	return err
}

// callAPI makes a request to a Slack Web API method and returns the response body if it indicates success
func (h *handler) callAPI(req *http.Request, clog *models.ChannelLog) ([]byte, error) {
	resp, respBody, err := h.RequestHTTP(req, clog)
	if err := handlers.ErrorFromResponse(resp, err); err != nil {
		return nil, err
	}

	ok, err := jsonparser.GetBoolean(respBody, "ok")
	if err != nil {
		return nil, channels.ErrResponseContent
	}

	if !ok {
		errDescription, err := jsonparser.GetString(respBody, "error")
		if err != nil {
			return nil, channels.ErrResponseContent
		}
		clog.Error(&svclogs.Error{Message: errDescription})
		return nil, channels.ErrFailedWithReason("", errDescription)
	}
	return respBody, nil
}

func newFormRequest(methodURL string, form url.Values, token string) (*http.Request, error) {
	req, err := http.NewRequest(http.MethodPost, methodURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("error building request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", token))
	return req, nil
}

// DescribeURN handles Slack user details
func (h *handler) DescribeURN(ctx context.Context, channel *models.Channel, urn urns.URN, clog *models.ChannelLog) (map[string]string, error) {
	resource := "/users.info"
	urlStr := apiURL + resource

	req, _ := http.NewRequest(http.MethodGet, urlStr, nil)

	req.Header.Add("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Add("Authorization", "Bearer "+channel.StringConfigForKey(configBotToken, ""))

	q := req.URL.Query()
	q.Add("user", urn.Path())
	req.URL.RawQuery = q.Encode()

	resp, respBody, err := h.RequestHTTP(req, clog)
	if err != nil || resp.StatusCode/100 != 2 {
		return nil, errors.New("unable to look up user info")
	}

	var uInfo *UserInfo
	if err := json.Unmarshal(respBody, &uInfo); err != nil {
		return nil, fmt.Errorf("unmarshal user info error:%s", err)
	}

	return map[string]string{"name": uInfo.User.RealName}, nil
}

// mtPayload is a struct that represents the body of a SendMmsg text part.
// https://api.slack.com/methods/chat.postMessage
type mtPayload struct {
	Channel string `json:"channel"`
	Text    string `json:"text"`
}

// moPayload is a struct that represents message payload from message type event.
// https://api.slack.com/events/message.im
type moPayload struct {
	Token string `json:"token,omitempty"`
	Event struct {
		Type        string `json:"type,omitempty"`
		Channel     string `json:"channel,omitempty"`
		User        string `json:"user,omitempty"`
		Text        string `json:"text,omitempty"`
		ChannelType string `json:"channel_type,omitempty"`
		Files       []File `json:"files"`
		BotID       string `json:"bot_id,omitempty"`
	} `json:"event,omitempty"`
	Type      string `json:"type,omitempty"`
	EventID   string `json:"event_id,omitempty"`
	EventTime int    `json:"event_time,omitempty"`
	Challenge string `json:"challenge,omitempty"`
}

// File is a struct that represents file item that can be present in Files list in message event, or in FileResponse
type File struct {
	ID                 string `json:"id"`
	Mimetype           string `json:"mimetype"`
	URLPrivateDownload string `json:"url_private_download"`
	PermalinkPublic    string `json:"permalink_public"`
}

// FileResponse is a struct that represents the response from a request in files.sharedPublicURL to make public and shareable a file that is sent in a message.
// https://api.slack.com/methods/files.sharedPublicURL.
type FileResponse struct {
	OK    bool   `json:"ok"`
	File  File   `json:"file"`
	Error string `json:"error"`
}

// FileParams is a file fetched from an outgoing attachment, to be uploaded to Slack.
type FileParams struct {
	File     []byte
	FileName string
}

// completeUploadFile is an item in the files param of files.completeUploadExternal.
// https://docs.slack.dev/reference/methods/files.completeUploadExternal/
type completeUploadFile struct {
	ID string `json:"id"`
}

// UserInfo is a struct that represents the response from request in users.info slack api method.
// https://api.slack.com/methods/users.info.
type UserInfo struct {
	Ok   bool `json:"ok"`
	User struct {
		RealName string `json:"real_name"`
	} `json:"user"`
}
