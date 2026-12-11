package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"

	"autobackup/internal/app"
	"autobackup/internal/service"
	"autobackup/internal/version"
)

// normalizeListen 校验并规范化 --listen；空主机按所有网卡处理，端口必须在
// 1-65535 之间，避免把非法地址交给 net/http 后才报错。
func normalizeListen(listen string) (string, error) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", fmt.Errorf("--listen 格式无效（应为 host:port）: %w", err)
	}
	if host == "" {
		host = "0.0.0.0"
	}
	if port == "" {
		return "", fmt.Errorf("--listen 缺少端口: %q", listen)
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return "", fmt.Errorf("--listen 端口 %q 无效：必须是 1-65535 的整数", port)
	}
	return net.JoinHostPort(host, strconv.Itoa(portNumber)), nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "错误:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		dataDir     string
		listen      string
		showVersion bool
	)
	flag.StringVar(&dataDir, "data-dir", "", "数据目录（默认与可执行文件同级）")
	flag.StringVar(&listen, "listen", "", "监听地址，如 0.0.0.0:8234（覆盖数据库设置）")
	flag.BoolVar(&showVersion, "version", false, "输出版本信息后退出")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "用法: %s [选项]\n\n选项:\n", filepath.Base(os.Args[0]))
		flag.PrintDefaults()
	}
	flag.Parse()

	if showVersion {
		fmt.Println(version.String())
		return nil
	}
	if flag.NArg() > 0 {
		return fmt.Errorf("未知参数: %v", flag.Args())
	}

	if listen != "" {
		normalized, err := normalizeListen(listen)
		if err != nil {
			return err
		}
		listen = normalized
	}

	if dataDir == "" {
		exe, err := os.Executable()
		if err != nil {
			return fmt.Errorf("无法确定可执行文件路径: %w", err)
		}
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		dataDir = filepath.Dir(exe)
	}
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		return fmt.Errorf("解析数据目录失败: %w", err)
	}
	dataDir = abs

	isService := service.IsWindowsService()
	opts := app.Options{DataDir: dataDir, Listen: listen, Console: !isService}
	runApp := func(ctx context.Context) error { return app.Run(ctx, opts) }

	// Windows 服务由 SCM 管理生命周期；普通进程监听 Ctrl+C 与 SIGTERM。
	if isService {
		return service.Run("AutoBackup", runApp)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runApp(ctx)
}
