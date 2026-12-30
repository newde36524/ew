//go:build !darwin

package utils

import "errors"

func InterfaceDialer(name string) (DialFunc, error) {
	return nil, errors.New("-interface 目前仅支持 macOS")
}
