package server

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"muse-bridge/internal/domain"
	"muse-bridge/internal/store"
)

// 媒体收发：
//
//   - 接收：Telegram 消息只存 file_id，Muse 在 /poll 里看到 media 元数据和
//     download_path，GET /media/{消息id} 时桥才去 Telegram 下载并缓存到磁盘，
//     之后直接发缓存。webhook 入库不被下载拖慢，没人看的媒体也不占盘。
//   - 发送：POST /reply-media 以 multipart 上传文件，桥按类型调
//     sendPhoto / sendVideo / sendDocument 等发出，不留记录。
//
// 两条路都用桥令牌鉴权，媒体只能被所属桥的令牌取到。

// handleMediaDownload 是 GET /media/{id}，id 是消息的数据库 id。
func (s *Server) handleMediaDownload(w http.ResponseWriter, r *http.Request) {
	b := bridgeFrom(r.Context())
	s.serveMedia(w, r, b.ID)
}

func (s *Server) serveMedia(w http.ResponseWriter, r *http.Request, bridgeID int64) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "消息 id 不对")
		return
	}
	mm, err := s.st.GetMessageMedia(r.Context(), id)
	if err != nil || (bridgeID != 0 && mm.BridgeID != bridgeID) {
		// 跨桥和不存在不区分，避免拿 id 探测别的桥的媒体。
		writeErr(w, http.StatusNotFound, "媒体不存在")
		return
	}
	media := domain.ParseMedia(mm.MediaJSON)
	if media == nil {
		writeErr(w, http.StatusNotFound, "这条消息没有媒体")
		return
	}

	path := media.LocalPath
	if path == "" || !fileExists(path) {
		path, err = s.downloadMediaCache(r, mm, media)
		if err != nil {
			var tooBig *mediaTooBigError
			if errors.As(err, &tooBig) {
				writeErr(w, http.StatusRequestEntityTooLarge, tooBig.Error())
				return
			}
			writeErr(w, http.StatusBadGateway, "从 Telegram 下载媒体失败: "+err.Error())
			return
		}
	}

	f, err := os.Open(path)
	if err != nil {
		writeErr(w, http.StatusNotFound, "媒体文件已不在服务器上")
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	filename := domain.DefaultFileName(media, id)
	disposition := "attachment"
	switch media.Kind {
	case "photo", "video", "animation", "video_note", "voice", "audio", "sticker":
		disposition = "inline"
	}
	w.Header().Set("Content-Disposition",
		mime.FormatMediaType(disposition, map[string]string{"filename": filename}))
	if media.MimeType != "" {
		w.Header().Set("Content-Type", media.MimeType)
	}
	w.Header().Set("Cache-Control", "private, max-age=86400")
	http.ServeContent(w, r, filename, st.ModTime(), f)
}

type mediaTooBigError struct{ size int64 }

func (e *mediaTooBigError) Error() string {
	return fmt.Sprintf("文件 %.1fMB 超过 Telegram 机器人下载的 20MB 上限，桥取不到本体", float64(e.size)/(1<<20))
}

// downloadMediaCache 从 Telegram 下载媒体到缓存目录并回写 media_json。
func (s *Server) downloadMediaCache(r *http.Request, mm *store.MessageMedia, media *domain.MediaInfo) (string, error) {
	if media.FileID == "" {
		return "", fmt.Errorf("没有 file_id")
	}
	if media.FileSize > domain.MaxDownloadBytes {
		return "", &mediaTooBigError{size: media.FileSize}
	}
	b, err := s.st.GetBridgeByID(r.Context(), mm.BridgeID)
	if err != nil {
		return "", err
	}
	client, err := s.svc.Client(r.Context(), b)
	if err != nil {
		return "", err
	}
	info, err := client.GetFile(r.Context(), media.FileID)
	if err != nil {
		return "", err
	}
	if info.FileSize > domain.MaxDownloadBytes {
		return "", &mediaTooBigError{size: info.FileSize}
	}
	if info.FilePath == "" {
		return "", fmt.Errorf("Telegram 没返回文件路径")
	}

	dir := filepath.Join(s.cfg.MediaDir(), strconv.FormatInt(mm.BridgeID, 10))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	// 扩展名优先用 Telegram 给的 file_path，其次按元数据推。
	ext := strings.ToLower(filepath.Ext(info.FilePath))
	if ext == "" || len(ext) > 10 {
		ext = domain.MediaExt(media)
	}
	final := filepath.Join(dir, "cache-"+strconv.FormatInt(mm.MessageID, 10)+ext)
	tmp := final + ".tmp-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	n, err := client.DownloadFile(r.Context(), info.FilePath, out, domain.MaxDownloadBytes)
	closeErr := out.Close()
	if err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return "", closeErr
	}
	if err := os.Rename(tmp, final); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}

	media.LocalPath = final
	media.FileSize = n
	if media.MimeType == "" {
		media.MimeType = mime.TypeByExtension(ext)
	}
	_ = s.st.UpdateMessageMedia(r.Context(), mm.MessageID, media.Marshal())
	return final, nil
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

// handleReplyMedia 是 POST /reply-media（multipart/form-data）。
//
// 字段：file（文件本体，必填）、id+lease_id（回复某条任务）或
// chat_id（主动发到已有会话）、caption、kind（可空自动判断，
// document 表示原样发文件）、parse_mode、ack（默认 true）。
func (s *Server) handleReplyMedia(w http.ResponseWriter, r *http.Request) {
	b := bridgeFrom(r.Context())
	r.Body = http.MaxBytesReader(w, r.Body, domain.MaxUploadBytes+(2<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeErr(w, http.StatusBadRequest, "需要 multipart/form-data 且文件不超过 50MB: "+err.Error())
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "缺少 file 文件字段")
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, domain.MaxUploadBytes+1))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "读取上传文件失败: "+err.Error())
		return
	}
	if int64(len(data)) > domain.MaxUploadBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "文件超过 Telegram 机器人发送的 50MB 上限")
		return
	}

	jobID, _ := strconv.ParseInt(r.FormValue("id"), 10, 64)
	chatID, _ := strconv.ParseInt(r.FormValue("chat_id"), 10, 64)
	caption := r.FormValue("caption")
	if caption == "" {
		caption = r.FormValue("text")
	}
	autoAck := r.FormValue("ack") != "false"
	mimeType := header.Header.Get("Content-Type")

	res, err := s.svc.SendMediaReply(r.Context(), b, jobID, r.FormValue("lease_id"), chatID,
		domain.MediaUpload{
			Kind:     strings.TrimSpace(r.FormValue("kind")),
			FileName: header.Filename,
			MimeType: mimeType,
			Data:     data,
			Caption:  caption,
		}, r.FormValue("parse_mode"), autoAck)
	if errors.Is(err, domain.ErrLeaseMismatch) {
		writeErr(w, http.StatusConflict, "lease_mismatch：租约已过期或消息已被重新认领")
		return
	}
	if isNotFound(err) {
		writeErr(w, http.StatusNotFound, "任务或会话不存在")
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	if jobID > 0 {
		s.svc.Typing.Stop(jobID)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "source": res.Source, "tg_message_id": res.TgMessageID,
		"parts": res.Parts, "sent_ids": res.SentIDs,
	})
}

// handleUpload 是 POST /upload（multipart）：先把文件传上来拿 upload_id，
// 再在 MCP send_message 里用 media.upload_id 引用，免得把文件塞成 base64。
// upload_id 一次性、24 小时有效，只属于上传它的那座桥。
func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	b := bridgeFrom(r.Context())
	r.Body = http.MaxBytesReader(w, r.Body, domain.MaxUploadBytes+(2<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeErr(w, http.StatusBadRequest, "需要 multipart/form-data 且文件不超过 50MB: "+err.Error())
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "缺少 file 文件字段")
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, domain.MaxUploadBytes+1))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "读取上传文件失败: "+err.Error())
		return
	}
	media, err := s.saveMediaBytes(b, data, header.Header.Get("Content-Type"),
		header.Filename, strings.TrimSpace(r.FormValue("kind")))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	now := s.svc.Now()
	_, _ = s.st.CleanupMediaUploads(r.Context(), now, mediaUploadMaxAgeSeconds)
	uploadID := "up_" + randomToken(16)
	if err := s.st.CreateMediaUpload(r.Context(), uploadID, b.ID, media.Marshal(), now); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "upload_id": uploadID,
		"kind": media.Kind, "file_name": media.FileName,
		"mime_type": media.MimeType, "file_size": media.FileSize,
		"expires_in_seconds": mediaUploadMaxAgeSeconds,
	})
}

func randomToken(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buf)
}

// handleJobMediaDownload 是 GET /media-job/{job_id}：下载 MCP 回复的媒体
// （视频/文件没内联时）。下载完成即删除任务与文件，不留记录。
func (s *Server) handleJobMediaDownload(w http.ResponseWriter, r *http.Request) {
	b := bridgeFrom(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "任务 id 不对")
		return
	}
	job, err := s.st.GetJob(r.Context(), id)
	if err != nil || job.BridgeID != b.ID || job.McpReplyMediaJSON == "" {
		writeErr(w, http.StatusNotFound, "媒体不存在")
		return
	}
	media := domain.ParseMedia(job.McpReplyMediaJSON)
	if media == nil || media.LocalPath == "" {
		writeErr(w, http.StatusNotFound, "媒体不存在")
		return
	}
	f, err := os.Open(media.LocalPath)
	if err != nil {
		writeErr(w, http.StatusNotFound, "媒体文件已不在服务器上")
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	filename := domain.DefaultFileName(media, id)
	w.Header().Set("Content-Disposition",
		mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	if media.MimeType != "" {
		w.Header().Set("Content-Type", media.MimeType)
	}
	http.ServeContent(w, r, filename, st.ModTime(), f)
	// 已交付：清除任务、消息与文件。
	_ = f.Close()
	_ = s.svc.Queue.DeleteJob(r.Context(), id)
}
