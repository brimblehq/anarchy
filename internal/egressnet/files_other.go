//go:build !linux

package egressnet

import "errors"

func checkPath(string) error { return errors.New("outgoing runtime requires Linux") }

func readPrivate(string) ([]byte, error) {
	return nil, errors.New("outgoing gateway runtime requires Linux")
}
func writePrivate(string, []byte) error { return errors.New("outgoing gateway runtime requires Linux") }
func (FileStore) Lock() (func(), error) {
	return nil, errors.New("outgoing gateway runtime requires Linux")
}
