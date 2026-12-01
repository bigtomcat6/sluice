//go:build !lifecyclefixture

package coreruntime

import "io"

func dispatchSignedCopy(r io.ReaderAt) (string, error) { return hashSignedCopy(r) }
