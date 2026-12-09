package main

import (
	"context"
	"net/http"

	"github.com/YukiYuigishi/apoke"
	"github.com/yukiyuigishi/outlook-transfer/internal/config"
	"github.com/yukiyuigishi/outlook-transfer/internal/control"
	"github.com/yukiyuigishi/outlook-transfer/internal/service"
)

func newRouter() http.Handler {
	return control.NewRouter(func(ctx context.Context) (service.Status, error) {
		cfg, err := config.Load()
		if err != nil {
			return service.Status{}, err
		}
		return service.ReadStatus(ctx, cfg.DBPath)
	})
}

func main() { apoke.Run(newRouter()) }
