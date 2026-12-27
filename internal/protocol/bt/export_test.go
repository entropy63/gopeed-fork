package bt

// Added in this fork of Gopeed (27 December 2026). For delete_test.go: it runs the whole
// downloader, which imports this package, so it cannot be part of it.

var (
	NewBTFixture = newBTFixture
	BTPayload    = btPayload
	BTPeer       = btPeer
	BTEventually = btEventually
)

func ClientPort() int {
	lock.Lock()
	defer lock.Unlock()
	return client.LocalPort()
}
