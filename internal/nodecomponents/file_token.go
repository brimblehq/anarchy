package nodecomponents

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"google.golang.org/grpc"
)

// FileToken sends the token in a root-only file and notices when the file changes, so every process on the machine
// moves to a replaced token on its next call. It only ever reads the file, and only a change on disk makes it read
// again: nothing Heracle answers can make it switch tokens, write, delete or go back to an older token.
type FileToken struct {
	path string
	logf func(string, ...any)

	mu     sync.Mutex
	token  string
	stamp  os.FileInfo
	warned time.Time
}

// NewFileToken reads the token once and refuses to start without a valid one.
func NewFileToken(path string, logf func(string, ...any)) (*FileToken, error) {
	stamp, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	token, err := ReadToken(path)
	if err != nil {
		return nil, err
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &FileToken{path: path, logf: logf, token: token, stamp: stamp}, nil
}

// Token is the token the next call sends: the file's, if it changed and holds a valid token; otherwise the last one.
func (t *FileToken) Token() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	stamp, err := os.Lstat(t.path)
	if err == nil && os.SameFile(stamp, t.stamp) && stamp.ModTime().Equal(t.stamp.ModTime()) && stamp.Size() == t.stamp.Size() {
		return t.token
	}
	token := ""
	if err == nil {
		token, err = ReadToken(t.path)
	}
	if err != nil {
		// Keep the last good token. The file is left alone: only the installer writes it.
		if time.Since(t.warned) > time.Minute {
			t.warned = time.Now()
			t.logf("node token file %s changed but can't be used, keeping the current token: %v", t.path, err)
		}
		return t.token
	}
	t.token, t.stamp = token, stamp
	return t.token
}

func (t *FileToken) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + t.Token()}, nil
}

func (*FileToken) RequireTransportSecurity() bool { return true }

// ConnectFile is Connect with the token read from tokenFile before every call.
func ConnectFile(address, tokenFile, caFile string, logf func(string, ...any)) (*grpc.ClientConn, error) {
	token, err := NewFileToken(tokenFile, logf)
	if err != nil {
		return nil, fmt.Errorf("node token: %w", err)
	}
	return connect(address, token, caFile)
}
