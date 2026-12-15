package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"mooncell/console/internal/browserworker"
)

// workerVersion is injected at build time via -ldflags "-X main.workerVersion=...".
var workerVersion = "dev"

func main() {
	var (
		configPath  = flag.String("config", "/etc/mooncell-browser/worker.toml", "worker.toml 绝对路径")
		runCheck    = flag.Bool("check", false, "以当前服务身份执行离线运行时自检并退出")
		jsonOutput  = flag.Bool("json", false, "与 --check 联用，以 JSON 输出自检报告")
		showVersion = flag.Bool("version", false, "打印版本号并退出")
	)
	flag.Parse()

	if *showVersion {
		fmt.Printf("mooncell-browser %s (%s/%s)\n", workerVersion, runtime.GOOS, runtime.GOARCH)
		return
	}

	loaded, err := browserworker.LoadWorkerConfig(*configPath)
	if err != nil {
		log.Fatalf("[mooncell-browser] 加载配置失败: %v", err)
	}

	if *runCheck {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		report := browserworker.RunCheck(ctx, loaded)
		if *jsonOutput {
			out, err := report.FormatJSON()
			if err != nil {
				log.Fatalf("[mooncell-browser] 序列化自检结果失败: %v", err)
			}
			fmt.Println(string(out))
		} else {
			fmt.Print(report.FormatText())
		}
		if !report.OK {
			os.Exit(1)
		}
		return
	}

	srv, err := browserworker.NewServer(loaded)
	if err != nil {
		log.Fatalf("[mooncell-browser] 初始化失败: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := srv.Serve(ctx); err != nil {
		log.Fatalf("[mooncell-browser] 服务异常退出: %v", err)
	}
}
