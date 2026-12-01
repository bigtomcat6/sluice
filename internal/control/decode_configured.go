package control

import (
	"strconv"
)

func positiveGeneration(s string) bool {
	n, err := strconv.ParseInt(s, 10, 64)
	return err == nil && n > 0 && strconv.FormatInt(n, 10) == s
}
func validDataListener(addr string) bool {
	if len(addr) < len("127.0.0.1:") || addr[:len("127.0.0.1:")] != "127.0.0.1:" {
		return false
	}
	port, err := strconv.Atoi(addr[len("127.0.0.1:"):])
	return err == nil && port >= 1024 && port <= 65535 && addr == "127.0.0.1:"+strconv.Itoa(port)
}
