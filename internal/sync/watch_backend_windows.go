//go:build windows

package sync

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	windowsRDCBufferSize    = 64 << 10 // 64 KiB: max safe buffer across local and SMB shares
	windowsRDCEventCap      = 4096
	windowsRDCErrorCap      = 64
	windowsRDCRetryInitial  = time.Second
	windowsRDCRetryMax      = 15 * time.Second
	windowsRDCPollingPrefix = "windows-rdc:"
	windowsRDCNotifyFilter  = windows.FILE_NOTIFY_CHANGE_FILE_NAME |
		windows.FILE_NOTIFY_CHANGE_DIR_NAME |
		windows.FILE_NOTIFY_CHANGE_SIZE |
		windows.FILE_NOTIFY_CHANGE_LAST_WRITE |
		windows.FILE_NOTIFY_CHANGE_CREATION
)

func newWatchBackend(excludes []string) (watchBackend, error) {
	return newWindowsWatchBackend(excludes)
}

type windowsWatchRootEntry struct {
	path      string
	recursive bool
	stopEv    windows.Handle
	done      chan struct{}
	stopOnce  sync.Once
}

func (r *windowsWatchRootEntry) signalStop() {
	r.stopOnce.Do(func() {
		if r.stopEv != 0 && r.stopEv != windows.InvalidHandle {
			_ = windows.SetEvent(r.stopEv)
		}
	})
}

type windowsWatchBackend struct {
	excludes []string
	events   chan backendEvent
	errors   chan error

	mu                sync.Mutex
	started           bool
	stopped           bool
	roots             map[string]*windowsWatchRootEntry
	rootDepths        map[string]int
	rootExtraDirs     map[string][]string
	rootScopes        map[string][]PollingScope
	pollingActive     map[string]bool
	onNativeLost      func()
	onPollingRequired func(PollingObligation) error
	onPollingReleased func(string) error

	stopCh     chan struct{}
	wg         sync.WaitGroup
	finishOnce sync.Once
}

var (
	_ watchBackend             = (*windowsWatchBackend)(nil)
	_ watchRootPlanObserver    = (*windowsWatchBackend)(nil)
	_ nativeEventLossBackend   = (*windowsWatchBackend)(nil)
	_ pollingOwnershipBackend  = (*windowsWatchBackend)(nil)
	_ createdSubtreePathFilter = (*windowsWatchBackend)(nil)
)

func newWindowsWatchBackend(excludes []string) (*windowsWatchBackend, error) {
	return &windowsWatchBackend{
		excludes:      normalizeExcludePatterns(excludes),
		events:        make(chan backendEvent, windowsRDCEventCap),
		errors:        make(chan error, windowsRDCErrorCap),
		roots:         make(map[string]*windowsWatchRootEntry),
		rootDepths:    make(map[string]int),
		rootExtraDirs: make(map[string][]string),
		rootScopes:    make(map[string][]PollingScope),
		pollingActive: make(map[string]bool),
		stopCh:        make(chan struct{}),
	}, nil
}

func (b *windowsWatchBackend) Name() string {
	return "windows-rdc"
}

func (b *windowsWatchBackend) Events() <-chan backendEvent {
	return b.events
}

func (b *windowsWatchBackend) Errors() <-chan error {
	return b.errors
}

func (b *windowsWatchBackend) bindNativeEventsLost(fn func()) {
	b.mu.Lock()
	b.onNativeLost = fn
	b.mu.Unlock()
}

func (b *windowsWatchBackend) bindPollingOwnership(
	onRequired func(PollingObligation) error,
	onReleased func(string) error,
) {
	b.mu.Lock()
	b.onPollingRequired = onRequired
	b.onPollingReleased = onReleased
	b.mu.Unlock()
}

func (b *windowsWatchBackend) setWatchRootPlan(roots []WatchRoot) {
	depths := make(map[string]int, len(roots))
	extras := make(map[string][]string, len(roots))
	scopes := make(map[string][]PollingScope, len(roots))
	for _, root := range roots {
		clean := filepath.Clean(root.Path)
		if root.Recursive && root.MaxDepth > 0 {
			depths[clean] = root.MaxDepth
			if len(root.ExtraDirectories) > 0 {
				extras[clean] = MergeExtraDirectories(extras[clean], root.ExtraDirectories)
			}
		}
		for _, sc := range root.Scopes {
			if sc.SyncDir == "" {
				continue
			}
			ps := PollingScope{Agent: sc.Agent, Root: filepath.Clean(sc.SyncDir)}
			if !slices.Contains(scopes[clean], ps) {
				scopes[clean] = append(scopes[clean], ps)
			}
		}
	}
	b.mu.Lock()
	b.rootDepths = depths
	b.rootExtraDirs = extras
	b.rootScopes = scopes
	b.mu.Unlock()
}

func (b *windowsWatchBackend) AddRecursive(root string, budget int) RecursiveWatchResult {
	clean := filepath.Clean(root)
	if budget <= 0 {
		return RecursiveWatchResult{
			Unwatched: 1,
			Err:       fmt.Errorf("watch budget exhausted for %s", clean),
		}
	}
	info, err := os.Stat(clean)
	if err != nil {
		return RecursiveWatchResult{Unwatched: 1, Err: err}
	}
	if !info.IsDir() {
		return RecursiveWatchResult{
			Unwatched: 1,
			Err:       fmt.Errorf("watch root %s is not a directory", clean),
		}
	}
	// Verify the directory can be opened for ReadDirectoryChanges before reporting success.
	h, err := openWindowsWatchDir(clean)
	if err != nil {
		return RecursiveWatchResult{Unwatched: 1, Err: err}
	}
	_ = windows.CloseHandle(h)

	if err := b.registerRoot(clean, true); err != nil {
		return RecursiveWatchResult{Unwatched: 1, Err: err}
	}
	return RecursiveWatchResult{
		Watched:   1,
		Allocated: 1,
	}
}

func (b *windowsWatchBackend) AddShallow(root string) error {
	clean := filepath.Clean(root)
	info, err := os.Stat(clean)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("watch root %s is not a directory", clean)
	}
	h, err := openWindowsWatchDir(clean)
	if err != nil {
		return err
	}
	_ = windows.CloseHandle(h)
	return b.registerRoot(clean, false)
}

func (b *windowsWatchBackend) registerRoot(clean string, recursive bool) error {
	b.mu.Lock()
	if b.stopped {
		b.mu.Unlock()
		return errors.New("windows watch backend stopped")
	}
	var old *windowsWatchRootEntry
	if existing, ok := b.roots[clean]; ok {
		if existing.recursive || !recursive {
			b.mu.Unlock()
			return nil
		}
		// Upgrade shallow -> recursive.
		old = existing
		delete(b.roots, clean)
	}
	stopEv, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		b.mu.Unlock()
		return fmt.Errorf("create stop event for %s: %w", clean, err)
	}
	entry := &windowsWatchRootEntry{
		path:      clean,
		recursive: recursive,
		stopEv:    stopEv,
		done:      make(chan struct{}),
	}
	b.roots[clean] = entry
	started := b.started
	if started {
		b.wg.Add(1)
	}
	b.mu.Unlock()

	if old != nil {
		old.signalStop()
		<-old.done
	}
	if started {
		go b.runRootWatcher(entry)
	}
	return nil
}

func (b *windowsWatchBackend) Remove(root string) error {
	clean := filepath.Clean(root)
	b.mu.Lock()
	entry, ok := b.roots[clean]
	if ok {
		delete(b.roots, clean)
	}
	started := b.started
	b.mu.Unlock()

	if ok {
		entry.signalStop()
		if started {
			<-entry.done
		} else {
			if entry.stopEv != 0 && entry.stopEv != windows.InvalidHandle {
				_ = windows.CloseHandle(entry.stopEv)
				entry.stopEv = 0
			}
		}
	}
	b.releaseRootPolling(clean)
	return nil
}

func (b *windowsWatchBackend) Start() error {
	b.mu.Lock()
	if b.stopped {
		b.mu.Unlock()
		return errors.New("windows watch backend stopped")
	}
	if b.started {
		b.mu.Unlock()
		return nil
	}
	b.started = true
	entries := make([]*windowsWatchRootEntry, 0, len(b.roots))
	for _, entry := range b.roots {
		entries = append(entries, entry)
	}
	b.wg.Add(len(entries))
	b.mu.Unlock()

	for _, entry := range entries {
		go b.runRootWatcher(entry)
	}
	return nil
}

func (b *windowsWatchBackend) Stop() {
	b.finishOnce.Do(func() {
		b.mu.Lock()
		b.stopped = true
		started := b.started
		entries := make([]*windowsWatchRootEntry, 0, len(b.roots))
		for _, entry := range b.roots {
			entries = append(entries, entry)
		}
		clear(b.roots)
		b.mu.Unlock()

		close(b.stopCh)
		for _, entry := range entries {
			entry.signalStop()
			if !started {
				if entry.stopEv != 0 && entry.stopEv != windows.InvalidHandle {
					_ = windows.CloseHandle(entry.stopEv)
					entry.stopEv = 0
				}
			}
		}
		if started {
			b.wg.Wait()
		}
		close(b.events)
		close(b.errors)
	})
}

func (b *windowsWatchBackend) shouldEnumerateCreatedSubtree(root, path string) bool {
	cleanRoot := filepath.Clean(root)
	b.mu.Lock()
	entry, ok := b.roots[cleanRoot]
	recursive := ok && entry.recursive
	b.mu.Unlock()
	return recursive && pathAtOrBelow(cleanRoot, path)
}

func (b *windowsWatchBackend) includeCreatedSubtreePath(root, path string, isDir bool) bool {
	cleanRoot := filepath.Clean(root)
	if shouldExcludeForRoot(b.excludes, path, cleanRoot) {
		return false
	}
	b.mu.Lock()
	limit := b.rootDepths[cleanRoot]
	extras := b.rootExtraDirs[cleanRoot]
	b.mu.Unlock()
	return watchDepthIncludePath(cleanRoot, path, isDir, limit, extras)
}

func (b *windowsWatchBackend) shouldDropPath(root, fullPath string, itemType backendItemType, recursive bool) bool {
	if shouldExcludeForRoot(b.excludes, fullPath, root) {
		return true
	}
	if !recursive {
		return false
	}
	b.mu.Lock()
	limit := b.rootDepths[root]
	extras := b.rootExtraDirs[root]
	b.mu.Unlock()
	if limit <= 0 {
		return false
	}
	return watchDepthShouldDropEvent(fullPath, root, itemType, limit, extras)
}

func openWindowsWatchDir(path string) (windows.Handle, error) {
	p16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	h, err := windows.CreateFile(
		p16,
		windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OVERLAPPED,
		0,
	)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return h, nil
}

func (b *windowsWatchBackend) runRootWatcher(entry *windowsWatchRootEntry) {
	defer b.wg.Done()
	defer close(entry.done)
	defer func() {
		if entry.stopEv != 0 && entry.stopEv != windows.InvalidHandle {
			_ = windows.CloseHandle(entry.stopEv)
			entry.stopEv = 0
		}
	}()

	ioEv, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		b.sendError(fmt.Errorf("windows-rdc create io event %s: %w", entry.path, err))
		return
	}
	defer func() { _ = windows.CloseHandle(ioEv) }()

	buf := make([]byte, windowsRDCBufferSize)
	backoff := windowsRDCRetryInitial
	wasDegraded := false

	for {
		if b.isRootStopping(entry) {
			return
		}

		handle, err := openWindowsWatchDir(entry.path)
		if err != nil {
			if !wasDegraded {
				wasDegraded = true
				b.requireRootPolling(entry.path)
			}
			if !b.waitRetry(entry, backoff) {
				return
			}
			backoff = min(backoff*2, windowsRDCRetryMax)
			continue
		}

		if wasDegraded {
			wasDegraded = false
			backoff = windowsRDCRetryInitial
			b.notifyNativeLost()
			b.emitReconcileRoot(entry)
			b.releaseRootPolling(entry.path)
		}

		stopped := b.watchHandleLoop(entry, handle, ioEv, buf)
		_ = windows.CloseHandle(handle)
		if stopped {
			return
		}

		// The handle failed (e.g., directory removed or recreated). Degrade
		// only this root to polling and retry reopening with backoff.
		if !wasDegraded {
			wasDegraded = true
			b.requireRootPolling(entry.path)
		}
		if !b.waitRetry(entry, backoff) {
			return
		}
		backoff = min(backoff*2, windowsRDCRetryMax)
	}
}

// watchHandleLoop drives overlapped ReadDirectoryChanges calls on handle until
// either entry/backend stops (returns true) or handle fails (returns false).
func (b *windowsWatchBackend) watchHandleLoop(
	entry *windowsWatchRootEntry,
	handle windows.Handle,
	ioEv windows.Handle,
	buf []byte,
) bool {
	waitHandles := []windows.Handle{ioEv, entry.stopEv}
	for {
		if b.isRootStopping(entry) {
			return true
		}
		if err := windows.ResetEvent(ioEv); err != nil {
			return false
		}
		var ov windows.Overlapped
		ov.HEvent = ioEv

		err := windows.ReadDirectoryChanges(
			handle,
			&buf[0],
			uint32(len(buf)),
			entry.recursive,
			windowsRDCNotifyFilter,
			nil,
			&ov,
			0,
		)
		if err != nil && !errors.Is(err, windows.ERROR_IO_PENDING) {
			return false
		}

		waitRes, waitErr := windows.WaitForMultipleObjects(waitHandles, false, windows.INFINITE)
		if waitErr != nil || waitRes == windows.WAIT_OBJECT_0+1 {
			// Stop requested: cancel pending I/O and wait for kernel completion
			// before returning so buf/ov are never freed while in flight.
			_ = windows.CancelIoEx(handle, &ov)
			var n uint32
			_ = windows.GetOverlappedResult(handle, &ov, &n, true)
			return true
		}

		var n uint32
		if ovErr := windows.GetOverlappedResult(handle, &ov, &n, false); ovErr != nil {
			if errors.Is(ovErr, windows.ERROR_OPERATION_ABORTED) && b.isRootStopping(entry) {
				return true
			}
			if errors.Is(ovErr, windows.ERROR_NOTIFY_ENUM_DIR) {
				b.notifyNativeLost()
				b.emitReconcileRoot(entry)
				continue
			}
			return false
		}

		if n == 0 {
			// Buffer overflow: kernel dropped events for this root, but the
			// subtree handle remains valid. Reconcile only this root without
			// degrading any other root to polling.
			b.notifyNativeLost()
			b.emitReconcileRoot(entry)
			continue
		}

		b.dispatchBuffer(entry, buf[:n])
	}
}

func (b *windowsWatchBackend) dispatchBuffer(entry *windowsWatchRootEntry, data []byte) {
	offset := uint32(0)
	overflowed := false

	for int(offset)+int(unsafe.Sizeof(windows.FileNotifyInformation{})) <= len(data) {
		raw := (*windows.FileNotifyInformation)(unsafe.Pointer(&data[offset]))
		nameBytes := raw.FileNameLength
		nameStart := offset + uint32(unsafe.Offsetof(raw.FileName))
		if int(nameStart+nameBytes) > len(data) {
			break
		}
		nameUTF16 := unsafe.Slice(&raw.FileName, nameBytes/2)
		relName := windows.UTF16ToString(nameUTF16)
		if relName != "" {
			fullPath := filepath.Clean(filepath.Join(entry.path, relName))
			op, checkDir := mapWindowsAction(raw.Action)
			if op != backendOpUnknown {
				itemType := backendItemUnknown
				if checkDir {
					if info, err := os.Lstat(fullPath); err == nil {
						if info.IsDir() {
							itemType = backendItemDirectory
						} else {
							itemType = backendItemFile
						}
					}
				}
				if !b.shouldDropPath(entry.path, fullPath, itemType, entry.recursive) {
					ev := backendEvent{
						Path:     fullPath,
						Root:     entry.path,
						Op:       op,
						ItemType: itemType,
					}
					if !b.trySendEvent(entry, ev) {
						overflowed = true
					}
				}
			}
		}
		if raw.NextEntryOffset == 0 {
			break
		}
		offset += raw.NextEntryOffset
	}

	if overflowed {
		b.notifyNativeLost()
		b.emitReconcileRoot(entry)
	}
}

func mapWindowsAction(action uint32) (backendOp, bool) {
	switch action {
	case windows.FILE_ACTION_ADDED:
		return backendOpCreate, true
	case windows.FILE_ACTION_REMOVED:
		return backendOpRemove, false
	case windows.FILE_ACTION_MODIFIED:
		return backendOpWrite, false
	case windows.FILE_ACTION_RENAMED_OLD_NAME:
		return backendOpRename, false
	case windows.FILE_ACTION_RENAMED_NEW_NAME:
		return backendOpCreate, true
	default:
		return backendOpUnknown, false
	}
}

func (b *windowsWatchBackend) trySendEvent(entry *windowsWatchRootEntry, ev backendEvent) bool {
	select {
	case b.events <- ev:
		return true
	case <-b.stopCh:
		return true
	default:
		return false
	}
}

func (b *windowsWatchBackend) emitReconcileRoot(entry *windowsWatchRootEntry) {
	ev := backendEvent{
		Path: entry.path,
		Root: entry.path,
		Op:   backendOpReconcileRootChange,
	}
	select {
	case b.events <- ev:
	case <-b.stopCh:
	}
}

func (b *windowsWatchBackend) sendError(err error) {
	select {
	case b.errors <- err:
	case <-b.stopCh:
	default:
	}
}

func (b *windowsWatchBackend) notifyNativeLost() {
	b.mu.Lock()
	fn := b.onNativeLost
	b.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (b *windowsWatchBackend) requireRootPolling(root string) {
	b.mu.Lock()
	if b.pollingActive[root] {
		b.mu.Unlock()
		return
	}
	scopes := slices.Clone(b.rootScopes[root])
	onReq := b.onPollingRequired
	if onReq != nil && len(scopes) > 0 {
		b.pollingActive[root] = true
	}
	b.mu.Unlock()

	if onReq == nil || len(scopes) == 0 {
		return
	}
	if err := onReq(PollingObligation{
		Key:    windowsRDCPollingPrefix + root,
		Scopes: scopes,
		Probe:  root,
	}); err != nil {
		log.Printf("windows-rdc require polling %s: %v", root, err)
		b.mu.Lock()
		delete(b.pollingActive, root)
		b.mu.Unlock()
	}
}

func (b *windowsWatchBackend) releaseRootPolling(root string) {
	b.mu.Lock()
	active := b.pollingActive[root]
	delete(b.pollingActive, root)
	onRel := b.onPollingReleased
	b.mu.Unlock()

	if !active || onRel == nil {
		return
	}
	if err := onRel(windowsRDCPollingPrefix + root); err != nil {
		log.Printf("windows-rdc release polling %s: %v", root, err)
	}
}

func (b *windowsWatchBackend) isRootStopping(entry *windowsWatchRootEntry) bool {
	select {
	case <-b.stopCh:
		return true
	default:
	}
	if entry.stopEv == 0 || entry.stopEv == windows.InvalidHandle {
		return true
	}
	res, err := windows.WaitForSingleObject(entry.stopEv, 0)
	return err != nil || res == windows.WAIT_OBJECT_0
}

func (b *windowsWatchBackend) waitRetry(entry *windowsWatchRootEntry, d time.Duration) bool {
	ms := uint32(d / time.Millisecond)
	if ms == 0 {
		ms = 1
	}
	res, err := windows.WaitForSingleObject(entry.stopEv, ms)
	if err != nil || res == windows.WAIT_OBJECT_0 {
		return false
	}
	return !b.isRootStopping(entry)
}
