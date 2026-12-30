package log

import (
	"fmt"
)

var IsShow = true

type LogInfo struct {
	format string
	method string
	v      []any
}

var logChan = make(chan LogInfo, 1000)

func init() {
	go func() {
		for v := range logChan {
			switch v.method {
			case "Printf", "Fatalf":
				fmt.Printf(v.format+"\n", v.v...)
			case "Println", "Fatal":
				fmt.Println(v.v...)
			default:
			}
		}
	}()
}

func pushLogInfo(logInfo LogInfo) {
	if !IsShow {
		return
	}
	select {
	case logChan <- logInfo:
	default:
		// 队列满时丢弃日志，避免阻塞
	}
}

func Printf(format string, v ...any) {
	l := LogInfo{
		format: format,
		method: "Printf",
		v:      v,
	}
	pushLogInfo(l)
}

func Println(v ...any) {
	l := LogInfo{
		method: "Println",
		v:      v,
	}
	pushLogInfo(l)
}

func Fatal(v ...any) {
	l := LogInfo{
		method: "Fatal",
		v:      v,
	}
	pushLogInfo(l)
}

func Fatalf(format string, v ...any) {
	l := LogInfo{
		format: format,
		method: "Fatalf",
		v:      v,
	}
	pushLogInfo(l)
}
