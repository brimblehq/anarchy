//go:build !linux

package egressnet

import "errors"

func CheckPrivatePath(string) error { return errors.New("outgoing runtime requires Linux") }

func ReadPrivateFile(string) ([]byte, error) {
	return nil, errors.New("outgoing gateway runtime requires Linux")
}
func WritePrivateFile(string, []byte) error {
	return errors.New("outgoing gateway runtime requires Linux")
}
func (FileStore) Lock() (func(), error) {
	return nil, errors.New("outgoing gateway runtime requires Linux")
}
