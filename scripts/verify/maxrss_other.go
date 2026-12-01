//go:build !unix

package main

import "os"

func maxRSS(*os.ProcessState) string { return "unknown" }
