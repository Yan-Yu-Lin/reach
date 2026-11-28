//go:build ignore

// fwd: loopback TCP forwarder for the Stage 5 lab. A target container runs
// it so the hub API appears at http://127.0.0.1:8080 (setup.sh accepts plain
// http only for loopback) without putting anything on the target's port 22.
//
//	go build -o fwd scripts/lab/fwd.go
//	fwd 127.0.0.1:8080 10.77.0.10:8080
package main

import (
	"io"
	"log"
	"net"
	"os"
)

func main() {
	if len(os.Args) != 3 {
		log.Fatal("usage: fwd LISTEN TARGET")
	}
	ln, err := net.Listen("tcp", os.Args[1])
	if err != nil {
		log.Fatal(err)
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			continue
		}
		go func(c net.Conn) {
			defer c.Close()
			u, err := net.Dial("tcp", os.Args[2])
			if err != nil {
				return
			}
			defer u.Close()
			go func() { _, _ = io.Copy(u, c); u.(*net.TCPConn).CloseWrite() }()
			_, _ = io.Copy(c, u)
		}(c)
	}
}
