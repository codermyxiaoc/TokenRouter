package sysutil

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"time"
)

// BootIDHeader 让客户端通过健康检查识别重启后的新进程。
const BootIDHeader = "X-Sub2API-Boot-ID"

var bootID = initBootID()

func initBootID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("%x-%x", os.Getpid(), time.Now().UnixNano())
}

// BootID 返回当前进程独有的启动标识。
func BootID() string {
	return bootID
}
