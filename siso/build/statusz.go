// Copyright 2025 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/admin"
)

func NewStatuszServer(ctx context.Context, b *Builder, dir string) error {
	grpcServer := grpc.NewServer()
	adminCleanup, err := admin.Register(grpcServer)
	if err != nil {
		return err
	}

	mux := http.NewServeMux()

	mux.Handle("/api/active_steps", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		activeSteps := b.ActiveSteps()
		buf, err := json.Marshal(activeSteps)
		if err != nil {
			http.Error(w, fmt.Sprintf("failed to json marshal: %v", err), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, err = w.Write(buf)
		if err != nil {
			slog.WarnContext(ctx, "failed to write active_steps response", "err", err)
		}
	}))

	mux.Handle("/api/progress", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		p := b.ProgressInfo()
		buf, err := json.Marshal(p)
		if err != nil {
			http.Error(w, fmt.Sprintf("failed to json marshal: %v", err), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, err = w.Write(buf)
		if err != nil {
			slog.WarnContext(ctx, "failed to write progress response", "err", err)
		}
	}))

	mainHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			grpcServer.ServeHTTP(w, r)
		} else {
			mux.ServeHTTP(w, r)
		}
	})

	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)

	s := &http.Server{
		Handler:   mainHandler,
		Protocols: &protocols,
	}
	lc := net.ListenConfig{}
	listener, err := lc.Listen(ctx, "tcp", "localhost:0")
	if err != nil {
		slog.WarnContext(ctx, "statusz listener error", "err", err)
		return err
	}
	defer func() {
		err := listener.Close()
		if err != nil {
			slog.WarnContext(ctx, "statusz listener close error", "err", err)
		}
		adminCleanup()
	}()

	s.Addr = listener.Addr().String()
	portFilename := filepath.Join(dir, ".siso_port")
	slog.InfoContext(ctx, "statusz port", "file", portFilename, "addr", s.Addr)
	err = os.WriteFile(portFilename, []byte(s.Addr), 0644)
	if err != nil {
		slog.WarnContext(ctx, "failed to write statusz port file", "file", portFilename, "err", err)
	}
	defer func() {
		err := os.Remove(portFilename)
		if err != nil {
			slog.WarnContext(ctx, "failed to remove statusz port file", "file", portFilename, "err", err)
		}
	}()

	go func() {
		<-ctx.Done()
		err := s.Close()
		if err != nil {
			slog.WarnContext(ctx, "statusz http close error", "err", err)
		}
	}()

	err = s.Serve(listener)
	if err != nil {
		slog.WarnContext(ctx, "statusz http serve error", "err", err)
	}
	return nil
}
