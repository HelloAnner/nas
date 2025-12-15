package main

/*
功能: NAS FTPS 上传与管理小工具。原有上传能力基础上，新增子命令：
  - nas ls  ：列出远端目录内容
  - nas pwd ：打印远端当前工作目录

作者: Anner
创建时间: 2025-12-15

说明:
  - 仍保持向后兼容：不带子命令时按原有 -local/-remote 参数执行上传；也支持 `nas upload ...`。
  - 所有连接参数从 config.toml 读取；日志、错误提示尽量友好并复用现有拨号与目录处理逻辑。
*/

import (
    "archive/zip"
    "crypto/tls"
    "context"
    "errors"
    "flag"
    "fmt"
    "io"
    "log"
    "os"
    "os/exec"
    "path"
    "path/filepath"
    "regexp"
    "strings"
    "sync"
    "sync/atomic"
    "time"

    "github.com/BurntSushi/toml"
    ftp "github.com/jlaffaye/ftp"
    "github.com/vbauerster/mpb/v8"
    "github.com/vbauerster/mpb/v8/decor"
)

// Config holds FTPS connection settings.
type Config struct {
    Host                string `toml:"host"`
    Port                int    `toml:"port"`
    Username            string `toml:"username"`
    Password            string `toml:"password"`
    // ftps_mode: "explicit" (default) or "implicit"
    FTPSMode            string `toml:"ftps_mode"`
    // If true, TLS cert is not verified (common for NAS with self‑signed certs).
    InsecureSkipVerify  bool   `toml:"insecure_skip_verify"`
    // Connection timeout seconds
    TimeoutSeconds      int    `toml:"timeout_seconds"`
    // Optional: disable EPSV (some NAS/routers have issues with EPSV in FTPS)
    DisableEPSV         bool   `toml:"disable_epsv"`
    // Optional: comma-separated file extensions to zip before upload, e.g. "csv,exe"
    ZipExts             string `toml:"zip_exts"`
    // Scheduler: if true, in -every 模式下某一轮失败将直接退出整个循环（默认 false=继续下一轮）
    EveryFailExit       bool   `toml:"every_fail_exit"`
    // Where to create tmp session dir: empty/"pwd"=当前工作目录(默认)；"exe"=可执行文件同目录；也可填绝对路径
    TmpBase             string `toml:"tmp_base"`
}

var gQuiet bool

// No code-level defaults: all connection fields must come from config.toml
func defaultConfig() Config { return Config{} }

func loadConfig(path string) (Config, error) {
    cfg := defaultConfig()
    if _, err := os.Stat(path); err != nil {
        if errors.Is(err, os.ErrNotExist) {
            return cfg, fmt.Errorf("未找到配置文件 %s（请创建并填写连接信息）", path)
        }
        return cfg, err
    }
    if _, err := toml.DecodeFile(path, &cfg); err != nil {
        return cfg, err
    }
    // Validate mandatory fields
    if strings.TrimSpace(cfg.Host) == "" {
        return cfg, fmt.Errorf("配置 host 不能为空")
    }
    if cfg.Port <= 0 {
        return cfg, fmt.Errorf("配置 port 必须为正整数")
    }
    if strings.TrimSpace(cfg.Username) == "" {
        return cfg, fmt.Errorf("配置 username 不能为空")
    }
    if cfg.Password == "" {
        return cfg, fmt.Errorf("配置 password 不能为空")
    }
    if strings.TrimSpace(cfg.FTPSMode) == "" {
        return cfg, fmt.Errorf("配置 ftps_mode 必须为 explicit 或 implicit")
    }
    if cfg.TimeoutSeconds <= 0 {
        return cfg, fmt.Errorf("配置 timeout_seconds 必须为正整数")
    }
    return cfg, nil
}

func main() {
    // 自定义顶层 Usage，展示子命令与示例
    flag.Usage = func() {
        fmt.Println("用法: nas <command> [options]\n")
        fmt.Println("可用命令:")
        fmt.Println("  upload   上传文件/目录（向后兼容：省略命令也会走上传）")
        fmt.Println("  ls       列出远端目录内容")
        fmt.Println("  pwd      显示远端当前工作目录\n")
        fmt.Println("示例:")
        fmt.Println("  nas upload -local ./data -remote /工作数据/data")
        fmt.Println("  nas ls /工作数据/data")
        fmt.Println("  nas pwd\n")
        fmt.Println("使用 'nas <command> -h' 查看该命令详细帮助。")
    }

    if len(os.Args) < 2 {
        // 兼容旧用法：直接 -local/-remote
        if hasOldUploadFlags(os.Args[1:]) {
            runUpload(os.Args[1:])
            return
        }
        flag.Usage()
        return
    }
    cmd := os.Args[1]
    switch cmd {
    case "upload":
        runUpload(os.Args[2:])
        return
    case "ls":
        runLs(os.Args[2:])
        return
    case "pwd":
        runPwd(os.Args[2:])
        return
    case "-h", "--help", "help":
        flag.Usage()
        return
    default:
        // 未识别：若看起来像旧版 flags（以 '-' 开头），按上传处理；否则报帮助。
        if strings.HasPrefix(cmd, "-") || hasOldUploadFlags(os.Args[1:]) {
            runUpload(os.Args[1:])
            return
        }
        fmt.Printf("未知命令: %s\n\n", cmd)
        flag.Usage()
        return
    }
}

// hasOldUploadFlags 判断是否为旧版直接使用 -local/-remote 等参数的调用。
func hasOldUploadFlags(args []string) bool {
    for _, a := range args {
        if strings.HasPrefix(a, "-local") || strings.HasPrefix(a, "-remote") || strings.HasPrefix(a, "-regex") {
            return true
        }
    }
    return false
}

// runUpload 保持原有上传逻辑，迁移为子命令与兼容入口共用。
func runUpload(argv []string) {
    var (
        localPath  string
        remotePath string
        regexPat   string
        cfgPath    string
        dryRun     bool
        listAfter  bool
        showProgress bool
        concurrency  int
        zipExtsFlag  string
        everyStr     string
        quiet        bool
        tmpBaseFlag  string
    )

    fs := flag.NewFlagSet("upload", flag.ContinueOnError)
    fs.SetOutput(os.Stdout)
    fs.StringVar(&localPath, "local", "", "本地路径：要上传的文件或目录（支持绝对/相对路径）")
    fs.StringVar(&remotePath, "remote", "", "NAS远程路径：目标目录（支持绝对/相对路径）")
    fs.StringVar(&regexPat, "regex", "", "可选：白名单正则（匹配文件名，命中才会上传）。未配置表示全部文件。")
    fs.StringVar(&cfgPath, "config", "config.toml", "配置文件路径，默认：config.toml")
    fs.BoolVar(&dryRun, "dry-run", false, "仅打印将要上传的文件，不实际上传")
    fs.BoolVar(&listAfter, "list", true, "上传完成后列出远程目标目录中的文件")
    fs.BoolVar(&showProgress, "progress", true, "显示进度条（禁用可减少终端输出冲突）")
    fs.IntVar(&concurrency, "concurrency", 1, "并发上传线程数（默认 1，建议 1~3，视网络/NAS 稳定性而定）")
    fs.StringVar(&zipExtsFlag, "zip-exts", "", "逗号分隔的后缀列表，命中的文件先压缩为zip再上传，例如: csv,exe")
    fs.StringVar(&everyStr, "every", "", "简单间隔，如 1min/5min/1h/5h；上一轮完成后再开始计时")
    fs.BoolVar(&quiet, "q", false, "静默模式：不输出任何日志/进度")
    fs.StringVar(&tmpBaseFlag, "tmp-base", "", "临时目录根：空或pwd=当前工作目录(默认)；exe=可执行文件目录；或绝对路径")
    fs.Usage = func() {
        fmt.Println("用法: nas upload -local <本地路径> -remote <远程目录> [其它选项]\n")
        fs.PrintDefaults()
        fmt.Println("\n示例:")
        fmt.Println("  nas upload -local ./data -remote /工作数据/backup")
        fmt.Println(`  nas upload -local ./notes -remote /工作数据/notes -regex '.*\.(md|txt)$'`)
        fmt.Println("  nas upload -local ./csv -remote /工作数据/csv -zip-exts csv")
    }
    if err := fs.Parse(argv); err != nil { return }

    if quiet {
        log.SetOutput(io.Discard)
        showProgress = false
        listAfter = false
        gQuiet = true
    }

    if localPath == "" || remotePath == "" {
        fs.Usage()
        os.Exit(2)
    }

    if everyStr != "" {
        dur, err := parseEvery(everyStr)
        if err != nil { log.Fatalf("every 参数无效: %v", err) }
        cfg, err := loadConfig(cfgPath)
        if err != nil { log.Fatalf("加载配置失败: %v", err) }
        scheduleLoop(dur, quiet, cfg.EveryFailExit)
        return
    }

    // Resolve local absolute path early (used for computing relative paths).
    absLocal, err := filepath.Abs(localPath)
    must(err)

    // Compile regex if provided.
    var re *regexp.Regexp
    if regexPat != "" {
        re, err = regexp.Compile(regexPat)
        if err != nil {
            log.Fatalf("正则无效: %v", err)
        }
    }

    // Load config
    cfg, err := loadConfig(cfgPath)
    must(err)

    // Prepare dailer closure for workers
    dailer := func() (*ftp.ServerConn, error) { return dialFTPS(cfg) }

    // Normalize remote directory path (FTP expects forward slashes)
    remoteBase := toFTPPath(remotePath)

    // Collect files to upload (with regex applied on base name)
    uploads := []filePair{}

    info, err := os.Stat(absLocal)
    must(err)
    if info.IsDir() {
        // Walk dir
        err = filepath.WalkDir(absLocal, func(p string, d os.DirEntry, err error) error {
            if err != nil { return err }
            if d.IsDir() { return nil }
            // Only files
            name := d.Name()
            if re != nil && !re.MatchString(name) {
                return nil
            }
            rel, err := filepath.Rel(absLocal, p)
            if err != nil { return err }
            rel = filepath.ToSlash(rel)
            remoteFile := ftpJoin(remoteBase, rel)
            fi, err := os.Stat(p)
            if err != nil { return err }
            uploads = append(uploads, filePair{Local: p, Remote: remoteFile, Size: fi.Size(), Rel: rel})
            return nil
        })
        must(err)
    } else {
        // Single file
        name := filepath.Base(absLocal)
        if re == nil || re.MatchString(name) {
            remoteFile := ftpJoin(remoteBase, name)
            fi, err := os.Stat(absLocal)
            must(err)
            uploads = append(uploads, filePair{Local: absLocal, Remote: remoteFile, Size: fi.Size(), Rel: name})
        } else {
            log.Printf("单文件 %s 未命中白名单正则，跳过。", name)
        }
    }

    if len(uploads) == 0 {
        log.Println("没有需要上传的文件（检查本地路径/正则）。")
        return
    }

    // Optional zip: build set from config or flag.
    zipList := strings.TrimSpace(zipExtsFlag)
    if zipList == "" {
        zipList = strings.TrimSpace(cfg.ZipExts)
    }
    var tmpSessionDir string
    tmpBase := chooseTmpBase(tmpBaseFlag, cfg.TmpBase)
    if zipList != "" {
        extSet := parseExtSet(zipList)
        // find candidates
        idx := make([]int, 0, len(uploads))
        var totalZipBytes int64
        for i, u := range uploads {
            if shouldZip(u.Local, extSet) {
                idx = append(idx, i)
                totalZipBytes += u.Size
            }
        }
        if len(idx) > 0 {
            if dryRun {
                for _, i := range idx {
                    if !gQuiet { fmt.Printf("DRY-RUN 压缩: %s -> %s.zip\n", uploads[i].Local, uploads[i].Remote) }
                }
            } else {
                log.Printf("准备压缩 %d 个文件（总计 %.1f MiB）", len(idx), float64(totalZipBytes)/1024.0/1024.0)
                tmpRoot := filepath.Join(tmpBase, "tmp")
                tmpSessionDir = filepath.Join(tmpRoot, "nas-uploader-"+time.Now().Format("20060102_150405"))
                must(os.MkdirAll(tmpSessionDir, 0755))

                // compression progress bar
                var compP *mpb.Progress
                var compBar *mpb.Bar
                var compCurrent atomic.Value // string
                if showProgress {
                    compP = mpb.New(mpb.WithWidth(48), mpb.WithRefreshRate(80*time.Millisecond))
                    compBar = compP.AddBar(totalZipBytes,
                        mpb.PrependDecorators(
                            decor.Name(" 压缩 ", decor.WC{W: 8}),
                            decor.CountersKibiByte("% .1f / % .1f"),
                        ),
                        mpb.AppendDecorators(
                            decor.Any(func(s decor.Statistics) string {
                                v := compCurrent.Load()
                                name := ""
                                if v != nil { name = shortName(filepath.Base(v.(string)), 36) }
                                if name == "" { return "" }
                                return " 正在: " + name + " "
                            }),
                            decor.Percentage(decor.WC{W: 5}),
                        ),
                    )
                }

                // do compression sequentially
                for _, i := range idx {
                    // zip destination mirrors rel path + .zip
                    zLocal := filepath.Join(tmpSessionDir, filepath.FromSlash(uploads[i].Rel)+".zip")
                    must(os.MkdirAll(filepath.Dir(zLocal), 0755))
                    compCurrent.Store(uploads[i].Local)
                    if err := zipSingleFileWithProgress(uploads[i].Local, zLocal, compBar); err != nil {
                        // cleanup then fail
                        _ = os.RemoveAll(tmpSessionDir)
                        _ = removeIfEmpty(filepath.Join(tmpBase, "tmp"))
                        if compP != nil { compP.Wait() }
                        log.Fatalf("压缩失败: %s -> %s: %v", uploads[i].Local, zLocal, err)
                    }
                    // replace entry to upload the zip
                    st, err := os.Stat(zLocal); must(err)
                    uploads[i].Local = zLocal
                    uploads[i].Remote = uploads[i].Remote + ".zip"
                    uploads[i].Size = st.Size()
                }
                if compP != nil { compP.Wait() }
                log.Printf("压缩完成，共 %d 个文件。", len(idx))
            }
        }
    }

    log.Printf("准备上传 %d 个文件至 %s", len(uploads), remoteBase)

    if dryRun {
        for _, u := range uploads {
            if !gQuiet { fmt.Printf("DRY-RUN: %s -> %s\n", u.Local, u.Remote) }
        }
        return
    }

    // Single overall progress bar only
    var p *mpb.Progress
    if showProgress && !dryRun {
        p = mpb.New(mpb.WithWidth(48), mpb.WithRefreshRate(80*time.Millisecond))
    }
    var overall *mpb.Bar
    var totalBytes int64
    for _, u := range uploads { totalBytes += u.Size }
    // dynamic file name displayed on the bar
    var currentFile atomic.Value // string path
    var activeUploads int64
    if p != nil {
        overall = p.AddBar(totalBytes,
            mpb.PrependDecorators(
                decor.Name(" 总进度 ", decor.WC{W: 9}),
                decor.CountersKibiByte("% .1f / % .1f"),
            ),
            mpb.AppendDecorators(
                decor.Any(func(s decor.Statistics) string {
                    v := currentFile.Load()
                    name := ""
                    if v != nil { name = shortName(filepath.Base(v.(string)), 36) }
                    ac := atomic.LoadInt64(&activeUploads)
                    if name == "" {
                        return ""
                    }
                    if ac <= 1 {
                        return " 正在: " + name + " "
                    }
                    return fmt.Sprintf(" 正在: %s (+%d) ", name, ac-1)
                }),
                decor.Percentage(decor.WC{W: 5}),
            ),
        )
    }

    // fail-fast: cancel all workers on first error
    ctx, cancel := context.WithCancel(context.Background())
    defer cancel()
    type result struct { idx int; err error }
    jobs := make(chan int)
    results := make(chan result)
    wg := &sync.WaitGroup{}
    if concurrency < 1 { concurrency = 1 }
    for w := 0; w < concurrency; w++ {
        wg.Add(1)
        go func() {
            defer wg.Done()
            // each worker keeps its own connection
            conn, err := dailer()
            if err != nil {
                results <- result{idx: -1, err: fmt.Errorf("建立连接失败: %w", err)}
                return
            }
            defer conn.Quit()
            // Ensure binary mode
            _ = conn.Type(ftp.TransferTypeBinary)

            for {
                var idx int
                var ok bool
                select {
                case <-ctx.Done():
                    return
                case idx, ok = <-jobs:
                    if !ok { return }
                }
                u := uploads[idx]
                dir := path.Dir(u.Remote)
                // attempt with retries and dynamic EPSV fallback
                const maxRetries = 3
                var lastErr error
                tryCfg := cfg
                // Track active uploads for UI
                atomic.AddInt64(&activeUploads, 1)
                defer atomic.AddInt64(&activeUploads, -1)
                for attempt := 1; attempt <= maxRetries; attempt++ {
                    // Ensure remote dir each attempt (connection may be new)
                    if err := ensureRemoteDir(conn, dir); err != nil {
                        lastErr = err
                        // On permission errors,不重试
                        if strings.Contains(strings.ToLower(err.Error()), "permission") {
                            log.Printf("创建远程目录失败 %s: %v", dir, err)
                            break
                        }
                        // 其它错误，重建连接再试
                    } else {
                        // Open and store
                        f, err := os.Open(u.Local)
                        if err != nil {
                            lastErr = err
                        } else {
                            // set current file for dynamic bar label
                            currentFile.Store(u.Local)
                            // Real-time progress: stream increments to overall bar;
                            // if this attempt fails, roll back the bytes we added.
                            var progressed int
                            var reader io.Reader = f
                            if overall != nil {
                                reader = io.TeeReader(reader, fileProgressWriter{bar: overall, progressed: &progressed})
                            }
                            lastErr = conn.Stor(u.Remote, reader)
                            _ = f.Close()
                            if lastErr == nil { break }
                            // rollback streamed bytes of this attempt
                            if overall != nil && progressed > 0 { overall.IncrBy(-progressed) }
                        }
                    }

                    // decide retry
                    if !isTransientErr(lastErr) || attempt == maxRetries {
                        break
                    }
                    // transient: rebuild connection, toggle EPSV on first retry
                    _ = conn.Quit()
                    if attempt == 1 && !tryCfg.DisableEPSV {
                        tryCfg.DisableEPSV = true
                    }
                    // brief backoff
                    time.Sleep(time.Duration(attempt) * 500 * time.Millisecond)
                    var dErr error
                    conn, dErr = dialFTPS(tryCfg)
                    if dErr != nil {
                        lastErr = fmt.Errorf("重连失败: %w", dErr)
                        break
                    }
                }
                results <- result{idx: idx, err: lastErr}
            }
        }()
    }

    // Feed jobs with cancel support
    go func() {
        for i := range uploads {
            select {
            case <-ctx.Done():
                close(jobs)
                wg.Wait()
                close(results)
                return
            case jobs <- i:
            }
        }
        close(jobs)
        wg.Wait()
        close(results)
    }()

    var firstErr error
    for res := range results {
        if res.err != nil {
            log.Printf("上传失败: %s -> %s: %v", uploads[res.idx].Local, uploads[res.idx].Remote, res.err)
            // 可读性更强的建议
            msg := strings.ToLower(res.err.Error())
            if strings.Contains(msg, "426") || strings.Contains(msg, "reset by peer") || strings.Contains(msg, "eof") {
                log.Println("提示：出现 426/EOF/Reset by peer，这通常是 FTPS 数据连接不稳定。")
                log.Println("建议：1) 并发使用 1（已默认）；2) 在 config.toml 加 disable_epsv = true；3) 仍异常可考虑改 SFTP；4) 已内置 TLS1.2+会话复用兼容性。")
            }
            cancel()
            if overall != nil { overall.Abort(true) }
            firstErr = res.err
            break
        }
    }
    if p != nil { p.Wait() }
    // cleanup temp session dir if created
    if tmpSessionDir != "" {
        _ = os.RemoveAll(tmpSessionDir)
        // if tmp root is empty, try to remove
        _ = removeIfEmpty(filepath.Join(tmpBase, "tmp"))
    }
    if firstErr != nil { log.Fatalf("检测到失败，已取消其余任务：%v", firstErr) }

    if listAfter {
        // List target directory root to show result (new conn to avoid reuse issues)
        conn, err := dailer()
        if err == nil {
            defer conn.Quit()
            log.Printf("列出远程目录: %s", remoteBase)
            entries, err := conn.List(remoteBase)
            if err != nil {
                log.Printf("列目录失败（可能权限受限或路径不存在）: %v", err)
            } else {
                printEntries(entries, true)
            }
        } else {
            log.Printf("列目录时建立连接失败: %v", err)
        }
    }
}

// runLs 实现 `nas ls [path]`。
func runLs(argv []string) {
    var cfgPath string
    var long bool
    var quiet bool
    var p string
    fs := flag.NewFlagSet("ls", flag.ContinueOnError)
    fs.SetOutput(os.Stdout)
    fs.StringVar(&cfgPath, "config", "config.toml", "配置文件路径，默认：config.toml")
    fs.BoolVar(&long, "l", false, "长列表显示（包含大小/时间）")
    fs.BoolVar(&quiet, "q", false, "静默模式：仅打印结果")
    fs.Usage = func() {
        fmt.Println("用法: nas ls [远程路径] [-l] [-config config.toml]\n")
        fmt.Println("默认列出当前工作目录（通常为共享根）。")
    }
    if err := fs.Parse(argv); err != nil { return }
    if fs.NArg() > 0 { p = fs.Arg(0) } else { p = "." }
    if quiet {
        log.SetOutput(io.Discard)
        gQuiet = true
    }
    cfg, err := loadConfig(cfgPath)
    must(err)
    conn, err := dialFTPS(cfg)
    must(err)
    defer conn.Quit()
    path := toFTPPath(p)
    entries, err := conn.List(path)
    if err != nil {
        // 帮助用户判断共享根
        log.Printf("列目录失败: %v\n提示：若你使用了 /volume1/...，请改为共享名路径（如 /工作数据/...）。根目录可写共享如下：", err)
        dumpRoot(conn)
        os.Exit(1)
    }
    printEntries(entries, long)
}

// runPwd 实现 `nas pwd`。
func runPwd(argv []string) {
    var cfgPath string
    var quiet bool
    fs := flag.NewFlagSet("pwd", flag.ContinueOnError)
    fs.SetOutput(os.Stdout)
    fs.StringVar(&cfgPath, "config", "config.toml", "配置文件路径，默认：config.toml")
    fs.BoolVar(&quiet, "q", false, "静默模式：仅打印结果")
    fs.Usage = func() {
        fmt.Println("用法: nas pwd [-config config.toml]")
    }
    if err := fs.Parse(argv); err != nil { return }
    if quiet { log.SetOutput(io.Discard); gQuiet = true }

    cfg, err := loadConfig(cfgPath)
    must(err)
    conn, err := dialFTPS(cfg)
    must(err)
    defer conn.Quit()
    if dir, err := conn.CurrentDir(); err == nil {
        fmt.Println(dir)
    } else {
        log.Fatalf("获取当前目录失败: %v", err)
    }
}

// printEntries 统一格式化输出目录项。
func printEntries(entries []*ftp.Entry, long bool) {
    for _, e := range entries {
        if long {
            typ := "-"
            if e.Type == ftp.EntryTypeFolder { typ = "d" }
            if e.Type == ftp.EntryTypeLink { typ = "l" }
            ts := e.Time.Format("2006-01-02 15:04:05")
            fmt.Printf("%s %10d %s %s\n", typ, e.Size, ts, e.Name)
        } else {
            label := "FILE"
            if e.Type == ftp.EntryTypeFolder { label = "DIR" }
            fmt.Printf("- [%s] %s\n", label, e.Name)
        }
    }
}

type filePair struct {
    Local  string
    Remote string
    Size   int64
    Rel    string // relative path from local root, using '/'
}

func must(err error) {
    if err != nil { log.Fatal(err) }
}

// uploadFile overwrites remote file if exists.
func uploadFile(c *ftp.ServerConn, localPath, remotePath string) error {
    f, err := os.Open(localPath)
    if err != nil { return err }
    defer f.Close()
    return c.Stor(remotePath, f)
}

// makeRemoteDirAll creates all components of the given remote directory path.
// It tolerates existing directories.
func makeRemoteDirAll(c *ftp.ServerConn, remoteDir string) error {
    if remoteDir == "." || remoteDir == "/" || remoteDir == "" {
        return nil
    }
    // Normalize start with '/' or relative as provided; split and iterate.
    parts := strings.Split(strings.Trim(remoteDir, "/"), "/")
    prefix := ""
    if strings.HasPrefix(remoteDir, "/") {
        prefix = "/"
    }
    cur := prefix
    for _, p := range parts {
        if p == "" { continue }
        if cur == "/" || cur == "" {
            cur = cur + p
        } else {
            cur = cur + "/" + p
        }
        // Try to change directory to detect existence
        if err := c.ChangeDir(cur); err != nil {
            if err := c.MakeDir(cur); err != nil {
                // If creation failed, check again if it exists now (concurrent creation case)
                if err2 := c.ChangeDir(cur); err2 != nil {
                    return err // still not exists -> return original error
                }
            }
        }
    }
    return nil
}

// ensureRemoteDir is like makeRemoteDirAll but also tolerates permissions issues at higher levels gracefully.
func ensureRemoteDir(c *ftp.ServerConn, remoteDir string) error {
    if err := makeRemoteDirAll(c, remoteDir); err != nil { return err }
    // Final check to ensure we can CWD into target
    if err := c.ChangeDir(remoteDir); err != nil {
        // If cannot enter, still may allow STOR with absolute path on some servers, but we conservatively fail
        return err
    }
    // go back to root
    _ = c.ChangeDir("/")
    return nil
}

// ftpJoin joins remote directory and file path components using '/'.
func ftpJoin(elem ...string) string {
    var cleaned []string
    for _, e := range elem {
        e = strings.Trim(e, "/")
        if e != "" { cleaned = append(cleaned, e) }
    }
    if len(cleaned) == 0 { return "/" }
    // Preserve leading slash if first element had it
    leading := strings.HasPrefix(elem[0], "/")
    s := strings.Join(cleaned, "/")
    if leading { return "/" + s }
    return s
}

// toFTPPath converts any local-style path to an FTP path using '/'.
func toFTPPath(p string) string {
    // Keep leading '/' if present; change separators to '/'
    if p == "" { return "/" }
    leading := strings.HasPrefix(p, "/")
    // filepath.ToSlash works fine for local separators
    s := filepath.ToSlash(p)
    s = strings.TrimSuffix(s, "/")
    if s == "" { return "/" }
    if leading {
        if !strings.HasPrefix(s, "/") { s = "/" + s }
    }
    return s
}

// dumpRoot lists the current working directory (usually the server-provided root)
// to help user find a writable share.
func dumpRoot(c *ftp.ServerConn) {
    entries, err := c.List(".")
    if err != nil {
        log.Printf("列根目录失败: %v", err)
        return
    }
    for _, e := range entries {
        typ := "FILE"
        if e.Type == ftp.EntryTypeFolder {
            typ = "DIR"
        }
        if !gQuiet { fmt.Printf("  - [%s] %s\n", typ, e.Name) }
    }
}

// dialFTPS creates and logs in an FTPS connection using config.
func dialFTPS(cfg Config) (*ftp.ServerConn, error) {
    addr := fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)
    tlsCfg := &tls.Config{InsecureSkipVerify: cfg.InsecureSkipVerify}
    // Improve FTPS data-conn compatibility: prefer TLS1.2 with session resumption
    // Many NAS (ProFTPD/vsftpd) expect TLS session reuse on data channel under FTPS.
    // Go can resume sessions when ClientSessionCache is set; TLS1.3 doesn't support the same reuse semantics.
    tlsCfg.MinVersion = tls.VersionTLS12
    tlsCfg.MaxVersion = tls.VersionTLS12
    if tlsCfg.ClientSessionCache == nil {
        tlsCfg.ClientSessionCache = tls.NewLRUClientSessionCache(64)
    }
    dialOpts := []ftp.DialOption{ftp.DialWithTimeout(time.Duration(cfg.TimeoutSeconds) * time.Second)}
    if cfg.DisableEPSV {
        // Some NAS/routers have issues with EPSV under FTPS; allow disabling
        dialOpts = append(dialOpts, ftp.DialWithDisabledEPSV(true))
    }
    mode := strings.ToLower(strings.TrimSpace(cfg.FTPSMode))
    switch mode {
    case "explicit":
        dialOpts = append(dialOpts, ftp.DialWithExplicitTLS(tlsCfg))
    case "implicit":
        dialOpts = append(dialOpts, ftp.DialWithTLS(tlsCfg))
    default:
        return nil, fmt.Errorf("未知的 ftps_mode: %q，应为 explicit 或 implicit", cfg.FTPSMode)
    }
    c, err := ftp.Dial(addr, dialOpts...)
    if err != nil { return nil, err }
    if err := c.Login(cfg.Username, cfg.Password); err != nil {
        _ = c.Quit()
        return nil, err
    }
    // Prefer binary transfer
    _ = c.Type(ftp.TransferTypeBinary)
    return c, nil
}

type barWriter struct{ bar *mpb.Bar }
func (w barWriter) Write(p []byte) (int, error) {
    if w.bar != nil && len(p) > 0 { w.bar.IncrBy(len(p)) }
    return len(p), nil
}

// fileProgressWriter increments overall bar during a single file attempt,
// and allows the caller to roll back bytes on failure by tracking progressed.
type fileProgressWriter struct{
    bar *mpb.Bar
    progressed *int
}
func (w fileProgressWriter) Write(p []byte) (int, error) {
    n := len(p)
    if n > 0 && w.bar != nil {
        w.bar.IncrBy(n)
        if w.progressed != nil { *w.progressed += n }
    }
    return n, nil
}

func max(a, b int) int { if a > b { return a } ; return b }

func shortName(s string, maxLen int) string {
    if maxLen <= 0 { return s }
    if len([]rune(s)) <= maxLen { return s }
    r := []rune(s)
    if maxLen <= 1 { return string(r[:maxLen]) }
    return string(r[:maxLen-1]) + "…"
}

// isTransientErr checks if an error likely represents a transient data-connection issue
// that is worth retrying (e.g., 426 reset, EOF, timeouts).
func isTransientErr(err error) bool {
    if err == nil { return false }
    s := strings.ToLower(err.Error())
    if strings.Contains(s, "426") || strings.Contains(s, "reset by peer") || strings.Contains(s, "eof") {
        return true
    }
    if strings.Contains(s, "timeout") || strings.Contains(s, "temporarily unavailable") {
        return true
    }
    return false
}

// parseExtSet converts a comma-separated list (e.g. "csv,exe,.zip") into a set without dots, lowercased.
func parseExtSet(list string) map[string]struct{} {
    m := make(map[string]struct{})
    for _, p := range strings.Split(list, ",") {
        e := strings.ToLower(strings.TrimSpace(p))
        e = strings.TrimPrefix(e, ".")
        if e == "" { continue }
        m[e] = struct{}{}
    }
    return m
}

func shouldZip(local string, set map[string]struct{}) bool {
    if len(set) == 0 { return false }
    e := strings.ToLower(strings.TrimPrefix(filepath.Ext(local), "."))
    _, ok := set[e]
    return ok
}

// zipSingleFile creates a zip archive containing only the src file at dstZip path.
func zipSingleFile(src, dstZip string) error {
    out, err := os.Create(dstZip)
    if err != nil { return err }
    defer out.Close()
    zw := zip.NewWriter(out)
    defer zw.Close()

    fi, err := os.Stat(src)
    if err != nil { return err }
    f, err := os.Open(src)
    if err != nil { return err }
    defer f.Close()

    hdr, err := zip.FileInfoHeader(fi)
    if err != nil { return err }
    // Only the base name inside the zip
    hdr.Name = filepath.Base(src)
    hdr.Method = zip.Deflate
    w, err := zw.CreateHeader(hdr)
    if err != nil { return err }
    if _, err := io.Copy(w, f); err != nil { return err }
    return zw.Close()
}

// zipSingleFileWithProgress is zipSingleFile but streams progress to bar by counting bytes read from src.
func zipSingleFileWithProgress(src, dstZip string, bar *mpb.Bar) error {
    out, err := os.Create(dstZip)
    if err != nil { return err }
    defer out.Close()
    zw := zip.NewWriter(out)
    defer zw.Close()

    fi, err := os.Stat(src)
    if err != nil { return err }
    f, err := os.Open(src)
    if err != nil { return err }
    defer f.Close()

    hdr, err := zip.FileInfoHeader(fi)
    if err != nil { return err }
    hdr.Name = filepath.Base(src)
    hdr.Method = zip.Deflate
    w, err := zw.CreateHeader(hdr)
    if err != nil { return err }
    var reader io.Reader = f
    if bar != nil {
        reader = io.TeeReader(reader, barWriter{bar: bar})
    }
    if _, err := io.Copy(w, reader); err != nil { return err }
    return zw.Close()
}

// removeIfEmpty removes dir if it is empty.
func removeIfEmpty(dir string) error {
    d, err := os.Open(dir)
    if err != nil { return err }
    defer d.Close()
    names, err := d.Readdirnames(1)
    if err == io.EOF {
        _ = d.Close()
        return os.Remove(dir)
    }
    _ = names
    return nil
}

// exeDir returns the absolute directory of the current executable, resolving symlinks.
func exeDir() string {
    exe, err := os.Executable()
    if err != nil { return "." }
    real, err := filepath.EvalSymlinks(exe)
    if err != nil { real = exe }
    d := filepath.Dir(real)
    if d == "" { return "." }
    return d
}

// chooseTmpBase decides the tmp base directory.
// Priority: flag > config > current working directory.
// Special values: "exe" => exeDir(); "pwd" or "" => os.Getwd().
func chooseTmpBase(flagVal, cfgVal string) string {
    pick := strings.TrimSpace(flagVal)
    if pick == "" { pick = strings.TrimSpace(cfgVal) }
    if pick == "" || strings.EqualFold(pick, "pwd") {
        if wd, err := os.Getwd(); err == nil { return wd }
        return "."
    }
    if strings.EqualFold(pick, "exe") {
        return exeDir()
    }
    // absolute or relative path provided
    if !filepath.IsAbs(pick) {
        if wd, err := os.Getwd(); err == nil {
            return filepath.Join(wd, pick)
        }
    }
    return pick
}

// parseEvery accepts values like "1min", "5min", "1h", "5h", also "1m", "5m".
func parseEvery(s string) (time.Duration, error) {
    x := strings.ToLower(strings.TrimSpace(s))
    repl := []struct{ old, new string }{
        {"minutes", "m"}, {"minute", "m"}, {"mins", "m"}, {"min", "m"},
        {"hours", "h"}, {"hour", "h"}, {"hrs", "h"}, {"hr", "h"},
    }
    for _, r := range repl { x = strings.ReplaceAll(x, r.old, r.new) }
    return time.ParseDuration(x)
}

// scheduleLoop re-exec current binary in a loop with the same args minus -every.
// Sleep starts after each run completes.
func scheduleLoop(every time.Duration, quiet bool, failExit bool) {
    exe, err := os.Executable()
    if err != nil { log.Fatalf("获取可执行路径失败: %v", err) }
    args := filterEveryArg(os.Args[1:])
    for {
        start := time.Now()
        cmd := exec.Command(exe, args...)
        if quiet {
            cmd.Stdout = io.Discard
            cmd.Stderr = io.Discard
        } else {
            cmd.Stdout = os.Stdout
            cmd.Stderr = os.Stderr
            log.Printf("计划任务：开始一次上传（间隔 %s）", every)
        }
        runErr := cmd.Run()
        if !quiet {
            if runErr != nil { log.Printf("本次上传失败：%v", runErr) } else { log.Printf("本次上传完成，用时 %s", time.Since(start)) }
        }
        if runErr != nil && failExit {
            if quiet { os.Exit(1) }
            log.Printf("检测到失败且 every_fail_exit=true，退出定时循环。")
            os.Exit(1)
        }
        time.Sleep(every)
    }
}

// filterEveryArg removes -every and its value from args (supports -every=1min and -every 1min forms).
func filterEveryArg(args []string) []string {
    out := make([]string, 0, len(args))
    skipNext := false
    for i, a := range args {
        if skipNext { skipNext = false; continue }
        if strings.HasPrefix(a, "-every=") { continue }
        if a == "-every" { if i+1 < len(args) { skipNext = true }; continue }
        out = append(out, a)
    }
    return out
}
