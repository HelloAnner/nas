# nas

一个简单好用的 FTPS 上传/浏览小工具（Go 编写）。支持：
- FTPS（Explicit/Implicit）连接，端口可配（默认 21）
- 使用 `config.toml` 管理地址/账户/密码（已在 `.gitignore` 忽略），仓库附带 `config.toml.example`
- 仅覆盖上传，不删除远端文件
- 保持目录结构一致（以 `-local` 指定路径为根）
- 正则白名单过滤（匹配文件名，不匹配不上传）
- 并发上传与进度条（适合大文件或海量小文件）
  - 仅显示“单个总进度条”（累计所有文件大小），更直观；若需要每文件进度可后续扩展。
  - 右侧实时显示“当前上传文件名”（并发>1 时显示“+N”提示仍有其它活跃上传）。
 - 新增：基础浏览命令
   - `nas ls [path]`：列出远端目录
   - `nas pwd`：打印远端当前工作目录

> 实测说明：多数 NAS 的 FTP/FTPS 登录后根目录为共享根（被 chroot），请将 `-remote` 指向共享名称而非 `/volume1/...`。例如：`-remote "/工作数据/xxx"`。

重要：代码中不内置任何连接参数（host/port/username/password/ftps_mode/insecure_skip_verify/timeout_seconds）。所有连接相关参数必须在 `config.toml` 中提供，否则程序会报错退出。

## 安装与构建

方式 A：使用 build.sh（推荐）
```bash
cd nas
./build.sh
# 产物：
#   dist/mac/nas
#   dist/linux/nas
#   dist/windows/nas.exe

# 运行本机（例如 macOS）
./dist/mac/nas -h
```

方式 B：直接 go 命令（仅构建当前平台）
```bash
cd nas
go build -o nas ./...
./nas -h
```
## 配置文件

- 示例：`nas/config.toml.example`
- 真实配置：`nas/config.toml`（已忽略入库）

可配置项（TOML，必须全部填写）：
```toml
host = "192.168.31.41"
port = 21
username = "Anner"
password = "Anner_login_123"   # 建议仅保存在本机 config.toml
ftps_mode = "explicit"          # explicit(默认，常用 21) / implicit(常用 990)
insecure_skip_verify = true      # 自签证书建议 true；如换正式证书可改为 false
timeout_seconds = 15
```

## 命令与参数

顶层帮助：
```bash
nas -h
```

子命令：
- `nas upload`：上传文件/目录（兼容旧版：不写 `upload` 也可以，直接 `nas -local ... -remote ...`）。
- `nas ls [path]`：列目录；不传 path 时等价于 `nas ls .`（通常是共享根）。
- `nas pwd`：显示远端当前工作目录。

`upload` 关键参数：
- `-local string`：本地文件或目录（支持绝对/相对）。若为目录，按其下相对路径保持结构上传。
- `-remote string`：远端目标目录（支持绝对/相对，建议指向共享，例如 `/工作数据/我的目录`）。
- `-regex string`：白名单正则，匹配“文件名”才上传；未配置表示全部文件。
- `-config string`：配置文件路径，默认 `config.toml`。
- `-dry-run`：仅打印将要上传的条目，不实际上传。
- `-list`：上传后列出远端目标目录，默认开启。
- `-progress`：是否显示进度条，默认 `true`。
- `-concurrency int`：并发上传线程数，默认 1；可按需调到 2 或 3 以提升速度（取决于网络/NAS 稳定性）。
- `-zip-exts string`：逗号分隔的后缀集合（不带点），命中的文件先压缩为 zip 再上传。临时目录位置由 `-tmp-base`/`tmp_base` 决定（见下）。示例：`-zip-exts csv,exe`。
- `-tmp-base string`：临时目录根；空或 `pwd`=当前工作目录（默认）；`exe`=可执行文件目录；或填绝对路径（例如：`/Users/anner/code/nas/nas`）。

`ls` 参数：
- `nas ls [-l] [path] [-config config.toml]`
  - `-l`：长列表，包含大小和时间戳。

`pwd` 参数：
- `nas pwd [-config config.toml]`
  
> 默认行为为“失败即终止”（fail-fast）：任一文件上传失败，会立即取消尚未开始的任务并以非零退出码结束。这样能保证“全部正确才算成功”。

更多帮助见：`nas <command> -h`。

## 使用示例

1) 全量上传（全部文件）：
```bash
nas upload \
  -local ./mydata \
  -remote "/工作数据/备份_2025"
```

2) 仅上传 .txt 与 .md（白名单）：
```bash
nas upload \
  -local ./notes \
  -remote "/工作数据/notes_sync" \
  -regex '.*\.(txt|md)$'
```

3) 预览将要上传哪些（不实际上传）：
```bash
nas upload \
  -local ./photos \
  -remote "/工作数据/photos_2025" \
  -regex '.*\.(jpg|png)$' \
  -dry-run
```

4) 并发与进度条：
```bash
nas upload \
  -local ./big_project \
  -remote "/工作数据/big_project" \
  -concurrency 6 -progress true
```

5) 浏览远端：
```bash
nas ls /工作数据/big_project
nas ls -l /工作数据
nas pwd
```

## 行为细节
- 覆盖策略（默认且唯一行为）：同名文件直接覆盖（FTP STOR），不需要也不提供任何参数开关；不会删除远端额外文件。
- 目录结构：以 `-local` 指定路径为根，计算相对路径并拼到 `-remote` 下。
- 正则白名单：只匹配“文件名”，匹配才上传；未配置则全量。
- 权限与共享：若出现 `Permission denied`，请把 `-remote` 改成一个你账号可写的共享名（例如 `/工作数据/...`）。
- 进度条：
  - 默认仅显示“单个总进度条”（按成功完成的文件累计推进）；`-progress false` 可关闭。
  - `-concurrency` 调大可提升吞吐，但也会增加 NAS/网络压力，酌情设置。
  
## 压缩上传（规避网盘/网关对特定后缀的拦截）
- 两种配置方式：
  1) 命令行：`-zip-exts csv,exe`；
  2) 配置文件：`zip_exts = "csv,exe"`；命令行参数优先级更高。
- 行为：匹配集合的文件会在“`-tmp-base`/`tmp_base` 指定的根”下的 `tmp/nas-uploader-...` 目录压缩为 `.zip` 后再上传，远端文件名会追加 `.zip`；不改动你的本地源文件。
- 清理：上传结束会清理本次临时目录；若 `tmp` 为空会一并删除。
- 进度：压缩阶段会先显示单独的“压缩进度条”（动态显示当前压缩的文件名），压缩完成后再显示“上传进度条”。

## 异常与建议
- 若看到 `426 Data connection: Connection reset by peer` 或 `EOF`：
  - 多为 FTPS 数据连接在并发/网络设备下不稳定；建议把并发降到 `-concurrency 1~2`；
  - 如仍有问题，可在 `config.toml` 中临时加 `disable_epsv = true`，部分路由/NAS 对 EPSV 在 TLS 下兼容性较差；
  - 局域网 FTPS 仍异常时，考虑改用 SFTP（需要 NAS 开启 SSH/SFTP）。

## 常见问题
- 我能用 `/volume1/...` 吗？
  - 通常不行。FTP/FTPS 登录后被限制在共享根，请用共享名路径（如 `/工作数据/...`）。
- 自签名证书怎么办？
  - `insecure_skip_verify = true` 可跳过校验；若更换了受信证书，请改为 `false`。

## 许可证
MIT（自定）。
