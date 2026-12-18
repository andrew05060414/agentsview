//go:build !darwin && !windows

package sync

func newWatchBackend(excludes []string) (watchBackend, error) {
	return newFSNotifyBackend(excludes)
}
