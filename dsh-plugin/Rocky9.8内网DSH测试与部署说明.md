# Qoder CodeCount — DeepSeek Harness (`dsh`) Rocky Linux 9.8 内网测试与使用说明

本指南用于将 **Qoder CodeCount（含 DeepSeek Harness 原生插件适配）** 离线部署到 **Rocky Linux 9.8** 内网环境，验证 `dsh` Agent 修改代码后的 AI 归属统计效果。

- **零外部依赖**：客户端与服务端均为 `CGO_ENABLED=0` 静态编译的 Linux 二进制（不依赖 glibc 版本或外部数据库），`dsh-plugin` 为纯 Node.js 零依赖插件（无需 `npm install`、无需联网）。
- **零侵入现有功能**：`dsh` 适配完全独立，不会影响机器上已有的 Qoder IDE/CLI、原有 Git Hooks，也不会阻断或修改 `dsh` 自身的工具执行流（所有 Hook 异常均 fail-open 放行）。

---

## 1. 离线包目录结构

解压 `qoder-codecount-rocky9-dsh.tar.gz` 后目录结构如下：

```text
qoder-codecount-rocky9-dsh/
├── bin/
│   ├── qoder-codecount-linux-amd64          # 客户端 CLI（x86_64，Rocky 9.8 常见架构）
│   ├── qoder-codecount-linux-arm64          # 客户端 CLI（aarch64）
│   ├── qoder-codecount-server-linux-amd64   # 服务端 + 内嵌看板（x86_64）
│   └── qoder-codecount-server-linux-arm64   # 服务端 + 内嵌看板（aarch64）
├── dsh-plugin/                              # DeepSeek Harness 原生 Cordis 插件（免构建）
│   ├── index.js
│   ├── index.d.ts
│   ├── package.json
│   ├── README.md
│   └── lib/
│       ├── extract.js
│       └── runner.js
├── scripts/
│   ├── start-server.sh                      # 服务端启动脚本参考
│   └── qoder-codecount-server.service       # systemd 服务单元参考
├── README.md                                # 本说明文档
└── SHA256SUMS                               # 包内核心文件校验清单
```

---

## 2. Rocky Linux 9.8 前置条件检查

在目标机器上确认以下基础环境（Rocky Linux 9.8 默认仓库即可满足）：

```bash
# 1. 确认系统架构（x86_64 用 amd64，aarch64 用 arm64）
uname -m

# 2. 确认 Git 版本（全局钩子要求 Git >= 2.9；Rocky 9.8 默认 Git 2.43+，已支持 --remerge-diff）
git --version

# 3. 确认 Node.js 版本（dsh-plugin 要求 Node >= 18）
node -v

# 4. 确认 DeepSeek Harness (dsh) 配置目录与已存在的 profile
ls -la "${DSH_HOME:-$HOME/.dsh}/profiles"
```

---

## 3. 解压与安装

### 3.1 解压并校验完整性

```bash
tar -xzf qoder-codecount-rocky9-dsh.tar.gz
cd qoder-codecount-rocky9-dsh

# 校验二进制与插件完整性
sha256sum -c SHA256SUMS
```

### 3.2 安装客户端二进制与 DSH 插件目录

根据 `uname -m` 选择对应架构（以下以常见的 `x86_64` / `amd64` 为例；ARM 机器将 `amd64` 改为 `arm64`）：

```bash
# 方案 A：系统级目录（需要 sudo，推荐多人共用开发机）
sudo install -m 0755 bin/qoder-codecount-linux-amd64 /usr/local/bin/qoder-codecount
sudo mkdir -p /opt/qoder-codecount
sudo cp -r dsh-plugin /opt/qoder-codecount/dsh-plugin

# 方案 B：仅当前用户目录（无需 sudo，推荐个人测试）
mkdir -p "$HOME/.local/bin" "$HOME/.qoder-codecount"
install -m 0755 bin/qoder-codecount-linux-amd64 "$HOME/.local/bin/qoder-codecount"
cp -r dsh-plugin "$HOME/.qoder-codecount/dsh-plugin"
export PATH="$HOME/.local/bin:$PATH"
```

验证客户端可用：

```bash
qoder-codecount version
```

---

## 4. 场景一：单机本机快速测试（无需先起服务端）

如果你只想先在 Rocky 9.8 本机验证「`dsh` 写代码 → 本地归属统计 → `qoder-codecount stats` 出数」，只需配置 **Git Hooks + DSH 插件**，暂不填服务端地址也能完整运行（数据会暂存在 `~/.qoder-codecount/local.db`）。

### 4.1 首次安装（本机从未装过 `qoder-codecount`）

```bash
# 仅配置全局 Git Hooks + DSH 插件，跳过 Qoder IDE 配置（--skip-qoder）
qoder-codecount install \
  --employee-id "TEST001" \
  --skip-qoder \
  --dsh-plugin "/opt/qoder-codecount/dsh-plugin"
```

> 若只安装了用户目录版本，将 `--dsh-plugin` 改为 `"$HOME/.qoder-codecount/dsh-plugin"`。
> 若只想注入某一个指定的 `dsh` profile（例如 `headless` 或 `web`），追加 `--dsh-profile headless`。

### 4.2 已有旧版 `qoder-codecount`（仅增量启用 DSH）

如果机器上已经安装并配置好了 Qoder 版 `qoder-codecount` 和 Git Hooks，**不要覆盖已有配置**，直接使用独立的 `dsh` 子命令即可：

```bash
# 仅向 ~/.dsh/profiles/*/cordis.patch.yml 注入受管理插件区块（加 --debug 便于首次联调）
qoder-codecount dsh install \
  --plugin "/opt/qoder-codecount/dsh-plugin" \
  --debug
```

### 4.3 检查安装状态

```bash
qoder-codecount dsh status
qoder-codecount doctor
```

正常输出应包含：
- `profile=<name> active (managed) .../cordis.patch.yml`
- `[OK]   DeepSeek Harness plugin active in ...`
- `[OK]   git core.hooksPath -> ...`

### 4.4 开启调试日志并执行端到端实测

首次在内网测试不同版本的 `dsh`，**强烈建议**先打开客户端 Hook 原始报文日志，方便核对字段：

```bash
# 编辑 ~/.qoder-codecount/config.json，增加 "debug_hook_log": true
cat ~/.qoder-codecount/config.json
```

示例 `~/.qoder-codecount/config.json`：

```json
{
  "server_url": "",
  "employee_id": "TEST001",
  "similarity_threshold": 0.5,
  "ignore_blank_lines": true,
  "debug_hook_log": true
}
```

接着找一个测试 Git 仓库执行真实操作：

```bash
# 1. 创建或进入一个测试 Git 仓库
mkdir -p /tmp/dsh-codecount-demo && cd /tmp/dsh-codecount-demo
git init
echo "package main" > main.go
git add main.go && git commit -m "init"

# 2. 启动你的内网 dsh，让 Agent 修改 main.go 或新建一个文件（例如写 10~20 行代码）
#    （注意：启动 dsh 时确保加载了已注入 cordis.patch.yml 的 profile）

# 3. 检查是否已采集到快照与 Hook 事件
qoder-codecount status
qoder-codecount doctor
tail -n 20 ~/.qoder-codecount/hook-debug.jsonl

# 4. 手工微调其中 1~2 行（可选，用于验证 AI 修改行识别），然后提交
git add -A
git commit -m "test dsh attribution"

# 5. 查看本机归属统计结果
qoder-codecount stats
```

预期效果：
- `qoder-codecount doctor` 的 `Recent Hook Events` 中能看到 `prompt-submit`、`post-tool`（`tool=dsh:<工具名>`）、`stop` 记录以及 `+N lines`。
- `qoder-codecount stats` 中 `AG_PURE`（纯 Agent 生成行）与 `AG_MOD`（Agent 生成后人工修改行）有准确行数与占比。

---

## 5. 场景二：内网服务端 + 看板联调

如需同时验证服务端汇总与 Web 看板：

### 5.1 启动服务端

**方式 A：本机回环快速测试（免口令）**

```bash
mkdir -p ./data
./bin/qoder-codecount-server-linux-amd64 \
  --listen 127.0.0.1:9090 \
  --db ./data/codecount-server.db
```

**方式 B：内网局域网监听（非回环监听强制要求 `--token`）**

```bash
mkdir -p /var/lib/qoder-codecount
./bin/qoder-codecount-server-linux-amd64 \
  --listen :9090 \
  --db /var/lib/qoder-codecount/server.db \
  --token "change-me-upload-token" \
  --admin-token "change-me-admin-token"
```

启动后浏览器访问 `http://<服务器IP>:9090/` 即可查看内嵌零 CDN 看板（默认免密读看板；如需读保护可加 `--read-token`）。

### 5.2 客户端对接服务端并补发本地队列

```bash
qoder-codecount install \
  --server "http://<服务器IP>:9090" \
  --token "change-me-upload-token" \
  --employee-id "TEST001" \
  --skip-qoder \
  --dsh-plugin "/opt/qoder-codecount/dsh-plugin"

# 将此前离线/单机测试积压的提交立刻推送到服务端
qoder-codecount flush
```

在看板的提交明细中，可以看到来自 DeepSeek Harness 的工具名均带有 `dsh:` 前缀（例如 `dsh:edit_file`、`dsh:bash:go`），与 Qoder IDE/CLI 的工具记录清晰区分。

---

## 6. `cordis.patch.yml` 配置细节与自定义项

`qoder-codecount dsh install` 会在每个 profile 的 `cordis.patch.yml` 末尾追加如下受管理区块（**绝不修改 `cordis.yml`**，也不会破坏文件中已有的注释与其他配置）：

```yaml
# BEGIN dsh-fos-codecount (managed)
- insert:
    - id: dsh-fos-codecount
      name: "/opt/qoder-codecount/dsh-plugin/index.js"
      config:
        cliPath: "/usr/local/bin/qoder-codecount"
        toolPrefix: "dsh:"
        debug: true
# END dsh-fos-codecount (managed)
```

插件支持的全部 `config` 可选项：

| 字段 | 默认值 | 说明 |
|---|---|---|
| `enabled` | `true` | 设为 `false` 可临时停用插件 |
| `cliPath` | `"qoder-codecount"` | `qoder-codecount` 二进制绝对路径 |
| `toolPrefix` | `"dsh:"` | 写入 `tool_name` 的前缀，设为空字符串 `""` 可关闭前缀 |
| `timeoutMs` | `5000` | 单次 Hook 子进程超时毫秒数，超时自动终止并放行 |
| `debug` | `false` | 设为 `true` 时将异常/超时输出到 stderr 或 Cordis logger |
| `extraReadOnlyTools` | `[]` | 额外需要在进程内直接跳过的只读工具名列表 |

---

## 7. 常见问题排查（Rocky Linux 9.8）

1. **执行 `dsh` 后 `hook-debug.jsonl` 为空**
   - 运行 `qoder-codecount dsh status`，确认你实际启动的 `dsh` profile 与注入的 `cordis.patch.yml` 路径一致（如果自定义了 `DSH_HOME`，执行命令前需先 `export DSH_HOME=...`）。
   - 确认 `cordis.patch.yml` 中开启了 `debug: true`，观察 `dsh` 启动日志是否有加载 `dsh-fos-codecount` 的报错；若 `qoder-codecount dsh status` 显示 `invalid`，直接重新运行一次 `qoder-codecount dsh install` 即可自动修复 `[]` 混合 YAML 问题。
   - 检查 `dsh-plugin` 目录及 `/usr/local/bin/qoder-codecount` 权限（若开启了 SELinux enforcing 且放在非标准目录，可检查 `ls -Z` 或临时移至 `/usr/local/bin` 与 `$HOME/.qoder-codecount/dsh-plugin`）。

2. **`hook-debug.jsonl` 有记录，但 `post-tool` 显示 `+0 lines` 或 `stats` 全计为人工**
   - 检查 `hook-debug.jsonl` 里 `pre-tool` 与 `post-tool` 的原始 JSON：
     - 是否缺少 `file_path` / `command`（可能内网 `dsh` 定制了不同的参数字段名）；
     - `tool_call_id` 在 `pre-tool` 和 `post-tool` 中是否一致；
     - `cwd` 是否落在 Git 仓库目录内。
   - 将脱敏后的 2~3 行 `hook-debug.jsonl` 样例反馈给研发，即可在 `dsh-plugin/lib/extract.js` 中补齐字段映射。

3. **提交后 `qoder-codecount stats` 没看到新提交**
   - 运行 `qoder-codecount doctor` 检查 `git core.hooksPath`。
   - 如果该测试仓库本地设置了 `core.hooksPath`（例如前端项目用了 Husky），会覆盖全局 Git Hooks，导致 `post-commit` 未触发；可换一个干净仓库验证或在该仓库钩子中链式调用 `qoder-codecount git-hook post-commit`。

4. **防火墙拦截看板端口（Rocky 9.8 默认开启 `firewalld`）**
   - 若服务端部署在 Rocky 9.8 上供其他机器访问 9090 端口，需放行端口：
     ```bash
     sudo firewall-cmd --add-port=9090/tcp --permanent
     sudo firewall-cmd --reload
     ```

---

## 8. 无损卸载与回滚

```bash
# 仅卸载 DSH 插件注入（不影响 Qoder 与 Git Hooks）
qoder-codecount dsh uninstall

# 完全卸载（同时还原 Qoder Hooks、全局 Git Hooks 与 DSH 插件）
qoder-codecount uninstall
```

测试完毕确认无误后，记得将 `~/.qoder-codecount/config.json` 中的 `"debug_hook_log"` 改回 `false`，并将 `cordis.patch.yml` 中的 `debug: true` 关闭（重新执行不带 `--debug` 的 `qoder-codecount dsh install` 即可自动更新）。
