//go:build postgres || mysql

// 实库测试环境。
//
// 连接来源按优先级：
//  1. 显式 DSN：TEST_PG_DSN / TEST_MYSQL_DSN（CI 的 service 容器，或你自己的库）。
//  2. 一次性容器：未设 DSN 且本机有 Docker 时，按需启动一个用完即删的容器。
//  3. 都没有：所有用例 t.Skip。
//
// Docker 在、容器却起不来（镜像拉不下来、挂载点不对……）时用例直接失败并说明原因，不会悄悄跳过——
// 否则实库回归一条都没跑，结果却显示通过。
//
// 一次性容器不占用本机固定端口：
//   - 端口发布到回环地址的临时端口（docker -p 127.0.0.1::5432），由 Docker 挑选空闲端口，
//     不会抢占 5432/3306，也不会与本机已在运行的容器/服务冲突；实际端口通过 docker port 读取。
//   - 镜像优先用本机已有的（TEST_PG_IMAGE / TEST_MYSQL_IMAGE 可指定），都没有才拉取默认镜像。
//   - 数据目录挂 tmpfs（挂载点跟随镜像声明的卷，PostgreSQL 17 与 18 的路径不同），不落盘、不留匿名卷；
//     带内存/CPU 上限，不与其它容器抢资源。
//   - 每个测试进程按需启动一次，TestMain 退出（含 Ctrl-C）时删除。设 FUSION_ITEST_KEEP=1 可保留现场。
//
// 若进程被强杀留下孤儿容器：docker rm -f $(docker ps -aq --filter label=fusion-itest=1)
package fusion_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const (
	itestLabel        = "fusion-itest=1"
	itestStartTimeout = 120 * time.Second
)

// itestSpec 描述一种实库的启动方式。
type itestSpec struct {
	kind          string
	envDSN        string   // 显式 DSN 环境变量名（优先）
	envImage      string   // 镜像覆盖环境变量名
	defaultImage  string   // 本机没有任何候选镜像时拉取
	imageHints    []string // 本机已有的候选镜像（按优先级）
	containerPort string   // 容器内端口
	driverName    string   // database/sql 驱动名
	tmpfs         []string
	env           []string
	args          []string // 传给镜像入口的参数
	dsn           func(host, port string) string
}

var itestPG = itestSpec{
	kind:          "postgres",
	envDSN:        "TEST_PG_DSN",
	envImage:      "TEST_PG_IMAGE",
	defaultImage:  "postgres:17",
	imageHints:    []string{"postgres:17.6", "postgres:17", "postgres:17.6-trixie", "postgres:18-trixie", "postgres:18-alpine", "pgvector/pgvector:pg17"},
	containerPort: "5432",
	driverName:    "pgx",
	tmpfs:         []string{"/var/lib/postgresql/data:rw,size=512m"},
	env:           []string{"POSTGRES_USER=fusion", "POSTGRES_PASSWORD=fusion", "POSTGRES_DB=fusion_test"},
	// 测试库不需要持久性保证：关掉 fsync 让启动与写入更快。
	args: []string{"-c", "fsync=off", "-c", "synchronous_commit=off", "-c", "full_page_writes=off"},
	dsn: func(host, port string) string {
		return fmt.Sprintf("host=%s port=%s user=fusion password=fusion dbname=fusion_test sslmode=disable", host, port)
	},
}

var itestMySQL = itestSpec{
	kind:          "mysql",
	envDSN:        "TEST_MYSQL_DSN",
	envImage:      "TEST_MYSQL_IMAGE",
	defaultImage:  "mysql:8.0",
	imageHints:    []string{"mysql:8.0.44", "mysql:8.0", "mysql:8.0.36", "mysql:8.4.5"},
	containerPort: "3306",
	driverName:    "mysql",
	tmpfs:         []string{"/var/lib/mysql:rw,size=768m"},
	env:           []string{"MYSQL_ROOT_PASSWORD=fusion", "MYSQL_DATABASE=fusion_test"},
	// parseTime 必须（time 字段）；multiStatements 供多语句 DDL；root 用户（镜像只建库不建普通用户）。
	args: []string{"--innodb-flush-log-at-trx-commit=0", "--sync-binlog=0", "--performance-schema=OFF"},
	dsn: func(host, port string) string {
		return fmt.Sprintf("root:fusion@tcp(%s:%s)/fusion_test?parseTime=true&multiStatements=true", host, port)
	},
}

// TestMain 负责在进程退出（含 Ctrl-C）时回收一次性容器。
func TestMain(m *testing.M) {
	code := make(chan int, 1)
	go func() { code <- m.Run() }()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)

	var exit int
	select {
	case exit = <-code:
	case s := <-sig:
		fmt.Fprintf(os.Stderr, "\nfusion-itest: received %v, stopping containers\n", s)
		exit = 130
	}
	itestStopAll()
	os.Exit(exit)
}

// itestServer 一个已启动（或启动失败）的一次性容器；按 kind 全局唯一。
type itestServer struct {
	once sync.Once
	dsn  string
	err  error
	name string
}

var (
	itestMu        sync.Mutex
	itestServers   = map[string]*itestServer{}
	itestStopped   bool
	itestDockerOK  bool
	itestDockerSet bool
)

// itestDSN 返回指定实库的 DSN；显式 DSN 优先，否则按需启动一次性容器。
func itestDSN(t *testing.T, sp itestSpec) string {
	t.Helper()
	if dsn := os.Getenv(sp.envDSN); dsn != "" {
		return dsn
	}
	if !itestDockerAvailable() {
		t.Skipf("set %s or install/start Docker to run %s integration tests", sp.envDSN, sp.kind)
	}
	itestMu.Lock()
	if itestStopped {
		// TestMain 已进入回收阶段（不应发生）：不再启动新容器。
		itestMu.Unlock()
		t.Skipf("itest containers already stopped")
	}
	srv, ok := itestServers[sp.kind]
	if !ok {
		srv = &itestServer{}
		itestServers[sp.kind] = srv
	}
	itestMu.Unlock()

	srv.once.Do(func() { itestStart(sp, srv) })
	if srv.err != nil {
		// Docker 在、容器却起不来（镜像拉不下来、挂载点不对……）是测试环境坏了：让整轮失败并说明原因，
		// 不能悄悄跳过——否则实库回归全部没跑，结果却显示通过。没有 Docker 才跳过（上面）。
		t.Fatalf("start %s container: %v (set %s to use an existing server)", sp.kind, srv.err, sp.envDSN)
	}
	return srv.dsn
}

// itestDockerAvailable 探测 Docker 守护进程是否可用（结果缓存）。
func itestDockerAvailable() bool {
	itestMu.Lock()
	set, ok := itestDockerSet, itestDockerOK
	itestMu.Unlock()
	if set {
		return ok
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err := exec.CommandContext(ctx, "docker", "info", "--format", "{{.ServerVersion}}").Run()
	ok = err == nil
	itestMu.Lock()
	itestDockerSet, itestDockerOK = true, ok
	itestMu.Unlock()
	return ok
}

// itestStart 启动一次性容器并等待就绪。
func itestStart(sp itestSpec, srv *itestServer) {
	image := itestPickImage(sp)
	name := fmt.Sprintf("fusion-itest-%s-%d", sp.kind, os.Getpid())
	srv.name = name

	args := []string{"run", "-d", "--rm",
		"--name", name,
		"--label", itestLabel,
		"--memory", "1g", "--memory-swap", "1g", "--cpus", "2",
		// 回环地址 + 临时端口：主机端口留空由 Docker 分配，不占用固定端口。
		"-p", "127.0.0.1::" + sp.containerPort,
	}
	for _, t := range itestTmpfs(sp, image) {
		args = append(args, "--tmpfs", t)
	}
	for _, e := range sp.env {
		args = append(args, "-e", e)
	}
	args = append(args, image)
	args = append(args, sp.args...)

	if out, err := dockerCmd(60*time.Second, args...); err != nil {
		srv.err = fmt.Errorf("docker run %s: %v: %s", image, err, out)
		return
	}

	port, err := itestHostPort(name, sp.containerPort)
	if err != nil {
		itestRemove(name)
		srv.err = err
		return
	}
	dsn := sp.dsn("127.0.0.1", port)
	if err := itestWaitReady(sp.driverName, dsn, itestStartTimeout); err != nil {
		itestRemove(name)
		srv.err = err
		return
	}
	srv.dsn = dsn
}

// itestPickImage 选镜像：环境变量 > 本机已有候选 > 默认镜像（必要时由 Docker 拉取）。
func itestPickImage(sp itestSpec) string {
	if img := strings.TrimSpace(os.Getenv(sp.envImage)); img != "" {
		return img
	}
	for _, img := range sp.imageHints {
		if err := exec.Command("docker", "image", "inspect", img).Run(); err == nil {
			return img
		}
	}
	return sp.defaultImage
}

// itestTmpfs 返回数据目录的 tmpfs 挂载参数。挂载点以镜像自己声明的卷为准：
// PostgreSQL 18 起镜像的卷从 /var/lib/postgresql/data 改成了 /var/lib/postgresql（数据放进它的子目录），
// 仍按旧路径挂载时容器直接退出、不发布端口。spec 里的路径与镜像一致时照用；不一致就挂到镜像声明的卷上。
func itestTmpfs(sp itestSpec, image string) []string {
	vols := imageVolumes(image)
	for _, v := range sp.tmpfs {
		for _, vol := range vols {
			if strings.TrimRight(v, "/") == strings.TrimRight(vol, "/") {
				return sp.tmpfs
			}
		}
	}
	if len(vols) == 0 {
		return sp.tmpfs
	}
	opts := "rw"
	if i := strings.IndexByte(sp.tmpfs[0], ':'); i >= 0 {
		opts = sp.tmpfs[0][i+1:]
	}
	out := make([]string, 0, len(vols))
	for _, vol := range vols {
		out = append(out, vol+":"+opts)
	}
	return out
}

// imageVolumes 返回镜像声明的卷路径（docker image inspect 的 Config.Volumes），拿不到时返回空。
func imageVolumes(image string) []string {
	out, err := dockerCmd(30*time.Second, "image", "inspect", image, "--format", "{{range $k, $v := .Config.Volumes}}{{$k}}\n{{end}}")
	if err != nil {
		return nil
	}
	var vols []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			vols = append(vols, line)
		}
	}
	return vols
}

// itestHostPort 读取 Docker 为容器端口分配的实际主机端口。
func itestHostPort(name, containerPort string) (string, error) {
	out, err := dockerCmd(15*time.Second, "port", name, containerPort+"/tcp")
	if err != nil {
		return "", fmt.Errorf("docker port %s: %v: %s", name, err, out)
	}
	port := ""
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if i := strings.LastIndexByte(line, ':'); i >= 0 {
			port = line[i+1:]
			// 优先 127.0.0.1 行
			if strings.HasPrefix(line, "127.0.0.1:") {
				break
			}
		}
	}
	if port == "" {
		return "", fmt.Errorf("no host port mapped for %s:%s (output %q)", name, containerPort, out)
	}
	return port, nil
}

// itestWaitReady 用真实驱动轮询到可连接且稳定（连续 3 次成功；MySQL 初始化后会重启一次）。
func itestWaitReady(driverName, dsn string, timeout time.Duration) error {
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	deadline := time.Now().Add(timeout)
	var lastErr error
	okRun := 0
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := db.PingContext(ctx)
		cancel()
		if err == nil {
			okRun++
			if okRun >= 3 {
				return nil
			}
		} else {
			okRun = 0
			lastErr = err
		}
		time.Sleep(400 * time.Millisecond)
	}
	return fmt.Errorf("%s not ready after %v (last error: %v)", driverName, timeout, lastErr)
}

func itestRemove(name string) {
	_, _ = dockerCmd(30*time.Second, "rm", "-f", name)
}

// itestStopAll 回收本进程启动的全部一次性容器（FUSION_ITEST_KEEP=1 时保留）。
func itestStopAll() {
	itestMu.Lock()
	names := make([]string, 0, len(itestServers))
	for _, srv := range itestServers {
		if srv.name != "" {
			names = append(names, srv.name)
		}
	}
	itestStopped = true
	itestMu.Unlock()
	if os.Getenv("FUSION_ITEST_KEEP") == "1" {
		if len(names) > 0 {
			fmt.Fprintf(os.Stderr, "fusion-itest: keeping containers (FUSION_ITEST_KEEP=1): %s\n", strings.Join(names, ", "))
		}
		return
	}
	var wg sync.WaitGroup
	for _, n := range names {
		wg.Add(1)
		go func(n string) { defer wg.Done(); itestRemove(n) }(n)
	}
	wg.Wait()
}

func dockerCmd(timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}
