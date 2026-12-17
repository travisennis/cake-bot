package bridge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/travisennis/cake-bot/internal/runner"
	"github.com/travisennis/cake-bot/internal/state"
	"github.com/travisennis/cake-bot/internal/telegram"
)

const (
	defaultAttachmentTTL = 7 * 24 * time.Hour
	defaultAttachmentMax = 10 << 20
)

var (
	errAttachmentTooLarge = errors.New("attachment exceeds the size limit")
	errAttachmentInvalid  = errors.New("attachment has an unusable remote path")
	attachmentExtPattern  = regexp.MustCompile(`^\.[a-z0-9]{1,10}$`)
)

// AttachmentsDir is the private directory beside the state file where inbound
// Telegram files are retained for cake to read.
func AttachmentsDir(statePath string) string {
	return filepath.Join(filepath.Dir(statePath), "attachments")
}

func (b *Bridge) attachmentsDir() string {
	return AttachmentsDir(b.Config.StatePath)
}

func (b *Bridge) attachmentLimit() int64 {
	if b.maxAttachmentSize > 0 {
		return b.maxAttachmentSize
	}
	return defaultAttachmentMax
}

func (b *Bridge) attachmentRetention() time.Duration {
	if b.attachmentTTL > 0 {
		return b.attachmentTTL
	}
	return defaultAttachmentTTL
}

// attachmentFile selects a supported attachment and its largest photo
// rendition. A non-empty unsupported flag means the message carried a media
// type the bridge deliberately rejects.
func attachmentFile(m *telegram.Message) (fileID string, size int64, photo, unsupported bool) {
	if m.Document != nil {
		if m.Document.FileID == "" {
			return "", 0, false, false
		}
		return m.Document.FileID, m.Document.FileSize, false, false
	}
	if len(m.Photo) > 0 {
		best := m.Photo[0]
		for _, candidate := range m.Photo[1:] {
			if photoArea(candidate) > photoArea(best) || photoArea(candidate) == photoArea(best) && candidate.FileSize > best.FileSize {
				best = candidate
			}
		}
		if best.FileID == "" {
			return "", 0, false, false
		}
		return best.FileID, best.FileSize, true, false
	}
	if m.Audio != nil || m.Voice != nil || m.Video != nil || m.VideoNote != nil || m.Sticker != nil || m.Animation != nil {
		return "", 0, false, true
	}
	return "", 0, false, false
}

func photoArea(p telegram.PhotoSize) int64 {
	area := int64(p.Width) * int64(p.Height)
	if area == 0 {
		return p.FileSize
	}
	return area
}

func attachmentPrompt(file, caption string) string {
	line := "[telegram attachment: " + file + "]"
	if caption = strings.TrimSpace(caption); caption != "" {
		return line + "\n" + caption
	}
	return line
}

func imageFallbackNotice(reason string) string {
	switch reason {
	case runner.ImageFallbackUnsupported:
		return "The selected model does not accept image attachments; the photo was sent as a file reference."
	case runner.ImageFallbackOneShot:
		return "Inline image attachments are unavailable in one-shot mode; the photo was sent as a file reference."
	case runner.ImageFallbackRejected:
		return "Cake could not attach the photo directly; it was sent as a file reference instead."
	default:
		return ""
	}
}

func attachmentErrorMessage(err error) string {
	switch {
	case errors.Is(err, errAttachmentTooLarge):
		return "That file is larger than the 10 MB limit."
	case errors.Is(err, errAttachmentInvalid):
		return "Telegram returned an unusable file path for that attachment."
	default:
		return "Could not download that attachment: " + err.Error()
	}
}

func (b *Bridge) saveAttachment(ctx context.Context, fileID string, size int64, photo bool) (string, error) {
	limit := b.attachmentLimit()
	if size > limit {
		return "", errAttachmentTooLarge
	}
	file, err := b.Telegram.GetFile(ctx, fileID)
	if err != nil {
		return "", fmt.Errorf("Telegram could not provide the file: %w", err)
	}
	if file.FileSize > limit {
		return "", errAttachmentTooLarge
	}
	base := path.Base(strings.ReplaceAll(file.FilePath, "\\", "/"))
	if base == "" || base == "." || base == ".." || strings.ContainsRune(base, 0) || strings.ContainsAny(base, `/\`) {
		return "", errAttachmentInvalid
	}
	ext := strings.ToLower(path.Ext(base))
	if !attachmentExtPattern.MatchString(ext) {
		ext = ""
	}
	if photo && ext == "" {
		ext = ".jpg"
	}
	dir := b.attachmentsDir()
	if err := ensureAttachmentDir(dir); err != nil {
		return "", fmt.Errorf("prepare attachment storage: %w", err)
	}
	f, err := os.CreateTemp(dir, "tg-*"+ext)
	if err != nil {
		return "", fmt.Errorf("create attachment file: %w", err)
	}
	name := f.Name()
	keep := false
	defer func() {
		if !keep {
			f.Close()
			os.Remove(name)
		}
	}()
	if err := f.Chmod(0600); err != nil {
		return "", fmt.Errorf("secure attachment file: %w", err)
	}
	if err := b.Telegram.DownloadFile(ctx, file.FilePath, f, limit); err != nil {
		if errors.Is(err, telegram.ErrFileTooLarge) {
			return "", errAttachmentTooLarge
		}
		return "", fmt.Errorf("download attachment: %w", err)
	}
	if err := f.Sync(); err != nil {
		return "", fmt.Errorf("sync attachment file: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("inspect attachment file: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return "", errAttachmentTooLarge
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("close attachment file: %w", err)
	}
	keep = true
	return name, nil
}

func ensureAttachmentDir(dir string) error {
	if dir == "" {
		return errors.New("attachment directory is not configured")
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
		info, err = os.Lstat(dir)
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("attachment path is not a private directory")
	}
	if info.Mode().Perm() != 0700 {
		if err := os.Chmod(dir, 0700); err != nil {
			return err
		}
	}
	return nil
}

// cleanupAttachments removes expired files that no queued, active, retryable,
// or pending-choice work references. It only deletes regular files and never
// follows a symlink.
func (b *Bridge) cleanupAttachments(d *state.Data) {
	dir := b.attachmentsDir()
	if err := ensureAttachmentDir(dir); err != nil {
		if b.Logger != nil {
			b.Logger.Printf("attachment cleanup skipped: %v", err)
		}
		return
	}
	referenced := map[string]bool{}
	add := func(files []string) {
		for _, file := range files {
			if file != "" {
				referenced[filepath.Clean(file)] = true
			}
		}
	}
	for _, lane := range d.Lanes {
		if lane == nil {
			continue
		}
		for i := range lane.Pending {
			add(lane.Pending[i].Attachments)
			add(lane.Pending[i].Images)
		}
		if lane.Active != nil {
			add(lane.Active.Attachments)
			add(lane.Active.Images)
		}
		if lane.Failed != nil {
			add(lane.Failed.Job.Attachments)
			add(lane.Failed.Job.Images)
		}
	}
	for _, choice := range d.Choices {
		add(choice.Attachments)
		add(choice.Images)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if b.Logger != nil {
			b.Logger.Printf("attachment cleanup failed: %v", err)
		}
		return
	}
	now := time.Now()
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		file := filepath.Join(dir, entry.Name())
		if referenced[filepath.Clean(file)] {
			continue
		}
		if now.Sub(info.ModTime()) < b.attachmentRetention() {
			continue
		}
		if err := os.Remove(file); err != nil && b.Logger != nil {
			b.Logger.Printf("could not remove expired attachment: %v", err)
		}
	}
}
