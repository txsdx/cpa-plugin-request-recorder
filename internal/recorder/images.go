package recorder

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Image and file archives share metadata and the bounded durable worker.
type ArchiveAsset struct {
	Filename  string `json:"filename,omitempty"`
	ID        string `json:"id"`
	SourceURL string `json:"source_url,omitempty"`
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
	Hash      string `json:"hash,omitempty"`
	MIME      string `json:"mime,omitempty"`
	Size      int64  `json:"size,omitempty"`
}

// ImageAsset names the image inventory; files use the same archive metadata.
type ImageAsset = ArchiveAsset

func imageID(source string) string {
	if id := inlineID(source); id != "" {
		return id
	}
	sum := sha256.Sum256([]byte(source))
	return hex.EncodeToString(sum[:])
}
func validSHA256(id string) bool {
	if len(id) != 64 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil && id == strings.ToLower(id)
}
func imageDirectory(cfg Config) string {
	if cfg.ImagesDir != "" {
		return cfg.ImagesDir
	}
	base := filepath.Base(cfg.DBPath)
	base = strings.TrimSuffix(base, filepath.Ext(base))
	return filepath.Join(filepath.Dir(cfg.DBPath), base+"-images")
}

var cacheImageName = regexp.MustCompile(`^[a-f0-9]{64}\.(png|jpg|gif|webp|bmp|avif|img)$`)
var cacheFileName = regexp.MustCompile(`^[a-f0-9]{64}\.bin$`)
var cacheTempName = regexp.MustCompile(`^\.rr-tmp-[a-f0-9]{32}$`)

type assetArchive struct {
	fileMode   bool
	inventory  archiveStore
	previews   *previewCache
	sizes      map[string]int64
	store      *Store
	root       *os.Root
	cfg        Config
	fetcher    *imageFetcher
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	queue      chan string
	jobsMu     sync.Mutex
	jobs       map[string]bool // false queued; true dirty while currently processing
	processing map[string]bool
	retries    map[string]bool
	filesMu    sync.Mutex
	used       int64
	serving    chan struct{}
}

func newImageArchive(cfg Config, store *Store) (*assetArchive, error) {
	return newAssetArchive(cfg, store, false)
}
func newFileArchive(cfg Config, store *Store) (*assetArchive, error) {
	cfg.ImagesDir = fileDirectory(cfg)
	cfg.MaxImageBytes, cfg.MaxImageStorageBytes = cfg.MaxFileBytes, cfg.MaxFileStorageBytes
	cfg.MaxImageFiles, cfg.MaxImagesPerRecord = cfg.MaxCachedFiles, cfg.MaxFilesPerRecord
	cfg.ImageWorkers, cfg.ImageDownloadTimeoutSeconds = cfg.FileWorkers, cfg.FileDownloadTimeoutSeconds
	cfg.ArchiveRemoteImages = cfg.ArchiveRemoteFiles
	return newAssetArchive(cfg, store, true)
}
func newAssetArchive(cfg Config, store *Store, files bool) (*assetArchive, error) {
	dir := imageDirectory(cfg)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	a := &assetArchive{fileMode: files, inventory: store.assetStore(files), previews: newPreviewCache(), sizes: map[string]int64{}, store: store, root: root, cfg: cfg, fetcher: newImageFetcher(), ctx: ctx, cancel: cancel, queue: make(chan string, 256), jobs: map[string]bool{}, processing: map[string]bool{}, retries: map[string]bool{}, serving: make(chan struct{}, 2)}
	f, err := root.Open(".")
	if err != nil {
		root.Close()
		cancel()
		return nil, err
	}
	entries, err := f.ReadDir(-1)
	f.Close()
	if err != nil {
		root.Close()
		cancel()
		return nil, err
	}
	for _, entry := range entries {
		if entry.Type().IsRegular() {
			if cacheTempName.MatchString(entry.Name()) {
				_ = root.Remove(entry.Name())
				continue
			}
			if a.cacheName(entry.Name()) {
				name := entry.Name()
				if !a.fileMode && strings.HasSuffix(name, ".img") {
					if renamed, err := a.renameImageExtension(name); err == nil {
						name = renamed
					} else {
						log.Printf("request-recorder: image filename update failed: %v", err)
					}
				}
				if _, counted := a.sizes[name]; counted {
					continue
				}
				if info, err := root.Lstat(name); err == nil && info.Mode().IsRegular() {
					a.used += info.Size()
					a.sizes[name] = info.Size()
				}
			}
		}
	}
	return a, nil
}
func (a *assetArchive) start() {
	for i := 0; i < a.cfg.ImageWorkers; i++ {
		a.wg.Add(1)
		go a.worker()
	}
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-a.ctx.Done():
				return
			case <-ticker.C:
				_ = a.collect(time.Now().Add(-5 * time.Minute))
				a.resume()
			}
		}
	}()
	a.resume()
}
func (a *assetArchive) resume() {
	ids, _ := a.inventory.pending(256)
	for _, id := range ids {
		if !a.pending(id) {
			a.enqueue(id)
		}
	}
}
func (a *assetArchive) close() error { a.cancel(); a.wg.Wait(); return a.root.Close() }
func (a *assetArchive) enqueue(id string) bool {
	a.jobsMu.Lock()
	defer a.jobsMu.Unlock()
	if a.ctx.Err() != nil {
		return false
	}
	if err := a.inventory.queue(id); err != nil {
		return false
	}
	if _, exists := a.jobs[id]; exists {
		if a.processing[id] {
			a.jobs[id] = true
		}
		return true
	}
	select {
	case a.queue <- id:
		a.jobs[id] = false
		return true
	default:
		return false
	}
}
func (a *assetArchive) worker() {
	defer a.wg.Done()
	for {
		select {
		case <-a.ctx.Done():
			return
		case id := <-a.queue:
			a.jobsMu.Lock()
			a.processing[id] = true
			a.jobsMu.Unlock()
			generation, _ := a.inventory.generation(id)
			complete := a.processGeneration(id, generation)
			a.jobsMu.Lock()
			currentGeneration, _ := a.inventory.generation(id)
			dirty := a.jobs[id] || currentGeneration != "" && currentGeneration != generation
			if complete && !dirty {
				_ = a.inventory.finishGeneration(id, generation)
			}
			delete(a.jobs, id)
			delete(a.processing, id)
			a.jobsMu.Unlock()
			if dirty {
				a.enqueue(id)
			} else if complete && len(a.queue) == 0 {
				a.resume()
			}
		}
	}
}

type imageSource struct{ id, url, name string }

func recordImageSources(r *Record, limit int) []imageSource {
	return imageSources(conversationMessages(r), limit)
}
func imageSources(messages []Message, limit int) []imageSource {
	sources := []imageSource{}
	seen := map[string]bool{}
	for _, m := range messages {
		for _, img := range m.Images {
			if img.URL == "" {
				continue
			}
			id := imageID(img.URL)
			if seen[id] {
				continue
			}
			seen[id] = true
			sources = append(sources, imageSource{id: id, url: img.URL})
			if len(sources) >= limit {
				return sources
			}
		}
	}
	return sources
}
func (a *assetArchive) process(id string) bool {
	generation, err := a.inventory.generation(id)
	return err == nil && a.processGeneration(id, generation)
}

func (a *assetArchive) processGeneration(id, generation string) bool {
	select {
	case a.store.archiveScans <- struct{}{}:
	case <-a.ctx.Done():
		return false
	}
	scanHeld := true
	defer func() {
		if scanHeld {
			<-a.store.archiveScans
		}
	}()
	a.jobsMu.Lock()
	force := a.retries[id]
	delete(a.retries, id)
	a.jobsMu.Unlock()
	r, err := a.store.getArchiveConversation(id)
	if err != nil {
		return false
	}
	var sources []imageSource
	if a.fileMode {
		sources = recordFileSources(r, a.cfg.MaxImagesPerRecord)
	} else {
		sources = recordImageSources(r, a.cfg.MaxImagesPerRecord)
	}
	holdsLargeSource := slices.ContainsFunc(sources, func(src imageSource) bool { return len(src.url) > 16<<10 })
	if !holdsLargeSource {
		<-a.store.archiveScans
		scanHeld = false
	}
	existing := map[string]ImageAsset{}
	assets := r.Images
	if a.fileMode {
		assets = r.Files
	}
	for _, im := range assets {
		existing[im.ID] = im
	}
	inventory := make([]ImageAsset, 0, len(sources))
	for _, src := range sources {
		asset, ok := existing[src.id]
		if !ok {
			asset = ImageAsset{ID: src.id, Status: "pending", Filename: src.name}
			if len(src.url) <= 16<<10 && !strings.HasPrefix(src.url, "data:") && inlineID(src.url) == "" {
				asset.SourceURL = src.url
			}
		}
		if force && asset.Status != "ready" {
			asset.Status = "pending"
			asset.Error = ""
		}
		if asset.Status == "ready" && !a.exists(asset) {
			asset.Status = "pending"
			asset.Error = ""
		}
		inventory = append(inventory, asset)
	}
	if assets == nil || !slices.Equal(assets, inventory) {
		if err := a.inventory.setForGeneration(id, inventory, generation); err != nil {
			return false
		}
	}
	for i, src := range sources {
		if a.ctx.Err() != nil {
			return false
		}
		if inventory[i].Status != "pending" {
			continue
		}
		asset := &inventory[i]
		if !strings.HasPrefix(src.url, "data:") && inlineID(src.url) == "" && !a.cfg.ArchiveRemoteImages {
			asset.Status = "blocked"
			asset.Error = "服务端远程资源保存已关闭"
		} else {
			err := a.archiveSource(id, src, asset)
			if err != nil {
				if a.ctx.Err() != nil {
					return false
				}
				asset.Status = "failed"
				asset.Error = err.Error()
				if a.fileMode {
					asset.Error = strings.ReplaceAll(asset.Error, "图片", "文件")
				}
			}
		}
		if err := a.inventory.setForGeneration(id, inventory, generation); err != nil {
			return false
		}
	}
	return true
}

// Both archives share two payload slots, independent of their configured
// worker counts. Each slot admits one asset up to its configured byte limit.
func (a *assetArchive) archiveSource(recordID string, src imageSource, asset *ImageAsset) error {
	select {
	case a.store.archiveFetches <- struct{}{}:
		defer func() { <-a.store.archiveFetches }()
	case <-a.ctx.Done():
		return a.ctx.Err()
	}
	if inlineID(src.url) != "" {
		value, err := a.store.readInline(recordID, src.url, a.cfg.MaxImageBytes)
		if err != nil {
			return err
		}
		src.url = value
	}
	ctx, cancel := context.WithTimeout(a.ctx, time.Duration(a.cfg.ImageDownloadTimeoutSeconds)*time.Second)
	defer cancel()
	data, mime, err := a.fetcher.fetchAsset(ctx, src.url, a.cfg.MaxImageBytes, a.fileMode)
	if err != nil {
		return err
	}
	hash, err := a.put(data)
	if err != nil {
		return err
	}
	asset.Hash, asset.MIME, asset.Size = hash, mime, int64(len(data))
	asset.Status, asset.Error = "ready", ""
	return nil
}

func imageExtension(mime string) string {
	return map[string]string{"image/png": "png", "image/jpeg": "jpg", "image/gif": "gif", "image/webp": "webp", "image/bmp": "bmp", "image/avif": "avif"}[mime]
}
func imageFileName(asset ImageAsset) string {
	if !validSHA256(asset.Hash) || imageExtension(asset.MIME) == "" {
		return ""
	}
	return asset.Hash + "." + imageExtension(asset.MIME)
}

// Existing .img archives contain original bytes. Rename only owned filenames;
// sniff the payload instead of trusting a URL suffix or response Content-Type.
func (a *assetArchive) renameImageExtension(old string) (string, error) {
	f, err := a.root.Open(old)
	if err != nil {
		return old, err
	}
	header, err := io.ReadAll(io.LimitReader(f, 512))
	f.Close()
	if err != nil {
		return old, err
	}
	hash := strings.TrimSuffix(old, ".img")
	name := imageFileName(ImageAsset{Hash: hash, MIME: sniffImageMIME(header)})
	if name == "" {
		return old, errors.New("existing image format is unrecognized")
	}
	if info, err := a.root.Lstat(name); err == nil {
		if !info.Mode().IsRegular() {
			return old, errors.New("image destination is not a regular file")
		}
		existing, err := a.root.Open(name)
		if err != nil {
			return old, err
		}
		data, err := io.ReadAll(io.LimitReader(existing, a.cfg.MaxImageBytes+1))
		existing.Close()
		if err != nil || imageBytesID(data) != hash {
			return old, errors.New("image destination integrity check failed")
		}
		if err := a.root.Remove(old); err != nil {
			return old, err
		}
		return name, nil
	} else if !os.IsNotExist(err) {
		return old, err
	}
	if err := a.root.Rename(old, name); err != nil {
		return old, err
	}
	return name, nil
}
func (a *assetArchive) exists(asset ImageAsset) bool {
	name := a.fileName(asset)
	if name == "" {
		return false
	}
	info, err := a.root.Lstat(name)
	return err == nil && info.Mode().IsRegular()
}
func (a *assetArchive) put(data []byte) (string, error) {
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	mime, err := a.payloadMIME(data)
	if err != nil {
		return "", err
	}
	name := a.fileName(ImageAsset{Hash: hash, MIME: mime})
	a.filesMu.Lock()
	defer a.filesMu.Unlock()
	if info, err := a.root.Lstat(name); err == nil {
		if !info.Mode().IsRegular() {
			return "", errors.New("图片存储目标不是普通文件")
		}
		oldFile, err := a.root.Open(name)
		var old []byte
		if err == nil {
			old, err = io.ReadAll(io.LimitReader(oldFile, a.cfg.MaxImageBytes+1))
			oldFile.Close()
		}
		if err == nil && imageBytesID(old) == hash {
			now := time.Now()
			_ = a.root.Chtimes(name, now, now) // protect the write-to-reference GC grace period
			return hash, nil
		}
		if err := a.root.Remove(name); err != nil {
			return "", errors.New("无法替换损坏的图片")
		}
		a.used -= a.sizes[name]
		delete(a.sizes, name)
	}
	if _, err := a.root.Lstat(name); os.IsNotExist(err) {
		a.used -= a.sizes[name]
		delete(a.sizes, name)
	}
	if len(a.sizes) >= a.cfg.MaxImageFiles {
		return "", errors.New("图片文件数达到上限，请清理过期记录或增大配额")
	}
	if int64(len(data)) > a.cfg.MaxImageStorageBytes-a.used {
		return "", errors.New("图片存储空间已达上限，请清理过期记录或增大配额")
	}
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	tmp := ".rr-tmp-" + hex.EncodeToString(random)
	f, err := a.root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", errors.New("无法创建图片文件")
	}
	defer a.root.Remove(tmp)
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return "", errors.New("无法写入图片文件")
	}
	if err = a.root.Rename(tmp, name); err != nil {
		return "", errors.New("无法提交图片文件")
	}
	a.used += int64(len(data))
	a.sizes[name] = int64(len(data))
	return hash, nil
}
func (a *assetArchive) read(asset ImageAsset) ([]byte, error) {
	name := a.fileName(asset)
	if name == "" || asset.Size < 0 || !a.fileMode && asset.Size < 1 || asset.Size > a.cfg.MaxImageBytes {
		return nil, errors.New("无效图片元数据")
	}
	select {
	case a.serving <- struct{}{}:
		defer func() { <-a.serving }()
	default:
		return nil, errImageBusy
	}
	a.filesMu.Lock()
	defer a.filesMu.Unlock()
	info, err := a.root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("图片文件不可用")
	}
	f, err := a.root.Open(name)
	if err != nil {
		return nil, errors.New("图片文件不可用")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, a.cfg.MaxImageBytes+1))
	if err != nil || int64(len(data)) != asset.Size || imageBytesID(data) != asset.Hash {
		return nil, errors.New("图片文件完整性检查失败")
	}
	mime, err := a.payloadMIME(data)
	if !a.fileMode && (err != nil || mime != asset.MIME) {
		return nil, errors.New("图片文件类型检查失败")
	}
	return data, nil
}

var errImageBusy = errors.New("图片读取并发已满")

func (a *assetArchive) collect(before time.Time) error {
	a.filesMu.Lock()
	defer a.filesMu.Unlock()
	refs, err := a.inventory.references()
	if err != nil {
		return err
	}
	f, err := a.root.Open(".")
	if err != nil {
		return err
	}
	entries, err := f.ReadDir(-1)
	f.Close()
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !a.cacheName(entry.Name()) {
			continue
		}
		hash := strings.SplitN(entry.Name(), ".", 2)[0]
		if refs[hash] {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.ModTime().Before(before) {
			continue
		}
		if err := a.root.Remove(entry.Name()); err != nil {
			return err
		}
		a.used -= a.sizes[entry.Name()]
		delete(a.sizes, entry.Name())
	}
	return nil
}
func (a *assetArchive) retry(id string) error {
	images, err := a.inventory.get(id)
	if err != nil {
		return err
	}
	a.jobsMu.Lock()
	a.retries[id] = true
	a.jobsMu.Unlock()
	for i := range images {
		if images[i].Status != "ready" {
			images[i].Status = "pending"
			images[i].Error = ""
		}
	}
	if err := a.inventory.set(id, images); err != nil {
		return err
	}
	if !a.enqueue(id) {
		return errors.New("图片保存队列已满，请稍后重试")
	}
	return nil
}
func (a *assetArchive) decorate(messages []Message, inventory []ImageAsset) {
	byID := map[string]ImageAsset{}
	for _, asset := range inventory {
		byID[asset.ID] = asset
	}
	for mi := range messages {
		for ii := range messages[mi].Images {
			img := &messages[mi].Images[ii]
			id := imageID(img.URL)
			img.ID = id
			img.URL = "" // never send a usable external image URL to the renderer
			if asset, ok := byID[id]; ok {
				img.Status = asset.Status
				img.Error = asset.Error
				img.MIME = asset.MIME
			} else if len(inventory) >= a.cfg.MaxImagesPerRecord {
				img.Status = "blocked"
				img.Error = "超过单条记录图片数量限制"
			} else {
				img.Status = "pending"
			}
		}
	}
}
func (a *assetArchive) status() map[string]any {
	a.jobsMu.Lock()
	jobs := len(a.jobs)
	a.jobsMu.Unlock()
	a.filesMu.Lock()
	used := a.used
	a.filesMu.Unlock()
	if a.fileMode {
		return map[string]any{"files_dir": imageDirectory(a.cfg), "file_storage_bytes": used, "max_cached_files": a.cfg.MaxImageFiles, "max_file_storage_bytes": a.cfg.MaxImageStorageBytes, "pending_file_records": jobs, "max_file_bytes": a.cfg.MaxImageBytes}
	}
	return map[string]any{"images_dir": imageDirectory(a.cfg), "image_storage_bytes": used, "max_image_files": a.cfg.MaxImageFiles, "max_image_storage_bytes": a.cfg.MaxImageStorageBytes, "pending_image_records": jobs, "max_image_bytes": a.cfg.MaxImageBytes}
}
func imageDownloadName(asset ImageAsset) string {
	ext := imageExtension(asset.MIME)
	return fmt.Sprintf("%s.%s", asset.ID, ext)
}

func (a *assetArchive) pending(id string) bool {
	a.jobsMu.Lock()
	defer a.jobsMu.Unlock()
	_, ok := a.jobs[id]
	return ok
}

func imageBytesID(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }
