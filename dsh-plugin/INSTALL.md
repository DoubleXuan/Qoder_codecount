# DeepSeek Harness (`dsh`) 安装与运维指南

本文档覆盖 **Qoder CodeCount + DeepSeek Harness（`dsh`）** 在企业内网中的全部安装方式、身份隔离规则、常见故障排查与无损回滚步骤。

---

## 1. 环境前置条件

- **操作系统**：Linux（Rocky Linux 9.8 / Ubuntu / CentOS 等）或 macOS
- **Git**：`>= 2.9`（推荐 `>= 2.36` 以支持合并提交 `--remerge-diff`）
- **Node.js**：`>= 18.0.0`（`dsh-plugin` 零外部依赖，无需 `npm install`）
- **DeepSeek Harness**：已初始化 `~/.dsh/profiles/<profile>/`（如 `web`、`dsh-tui`、`headless`；若自定义了目录，请先设置 `export DSH_HOME=/path/to/dsh`）

---

## 2. 四种典型安装场景

### 场景 A：全新单机测试（仅本机统计，不连服务端）

无需配置 `--server` 和 `--token`，所有统计保存在本机 `~/.qoder-codecount/local.db`：

```bash
# 1. 放置二进制与插件目录（以 x86_64 为例）
mkdir -p "$HOME/.local/bin" "$HOME/.qoder-codecount"
install -m 0755 qoder-codecount-linux-amd64 "$HOME/.local/bin/qoder-codecount"
cp -r dsh-plugin "$HOME/.qoder-codecount/dsh-plugin"
export PATH="$HOME/.local/bin:$PATH"

# 2. 初始化全局 Git Hooks + DSH 插件（跳过 Qoder IDE 配置）
qoder-codecount install \
  --skip-qoder \
  --dsh-plugin "$HOME/.qoder-codecount/dsh-plugin"

# 3. 检查状态
qoder-codecount dsh status
qoder-codecount doctor
```

提交代码后直接运行 `qoder-codecount stats` 即可查看本机统计结果。

---

### 场景 B：内网多用户共用开发机（按 Linux 用户完全隔离）

一台 Rocky Linux 开发机上有多个员工各自用自己的 Linux 账号登录时，**程序与插件全机只装一份，每个员工在自己账号下初始化一次即可**（各自的配置、SQLite 数据库、Git 身份和 `dsh` profile 完全隔离在各自的 `$HOME` 下）：

```bash
# 第一步（管理员执行一次）：安装共享二进制与只读插件目录
sudo install -m 0755 qoder-codecount-linux-amd64 /usr/local/bin/qoder-codecount
sudo mkdir -p /opt/qoder-codecount
sudo cp -r dsh-plugin /opt/qoder-codecount/dsh-plugin
sudo chmod -R a+rX /opt/qoder-codecount/dsh-plugin

# 第二步（每位员工在自己的 Linux 用户下执行一次）：
qoder-codecount install \
  --server "http://<内网服务端IP>:9090" \
  --token "<服务端配置的API_TOKEN>" \
  --employee-id "<本人真实工号，可选>" \
  --skip-qoder \
  --dsh-plugin "/opt/qoder-codecount/dsh-plugin"
```

> **提示**：看板按 Git 提交的 `author_email` 聚合，请确保每位员工已配置好公司邮箱：
> `git config --global user.email "name@company.com"`

---

### 场景 C：已有 Qoder 版客户端，仅增量启用 DSH

如果机器上已经装过旧版 `qoder-codecount` 且 Git Hooks 已配置好，只需替换新版二进制并执行独立的 `dsh` 子命令（**不会改动已有的 Qoder 配置或 Git Hooks**）：

```bash
# 自动扫描 $DSH_HOME/profiles/* 并写入受管理区块
qoder-codecount dsh install --plugin "/opt/qoder-codecount/dsh-plugin"

# 若只想启用某一个指定 profile（如 web 或 dsh-tui）
qoder-codecount dsh install --plugin "/opt/qoder-codecount/dsh-plugin" --profile web

# 首次联调可打开插件调试日志
qoder-codecount dsh install --plugin "/opt/qoder-codecount/dsh-plugin" --debug
```

---

### 场景 D：通过内网 `dsh-factory` 统一分发插件

若团队通过内网 `dsh-factory` 仓库将插件直接打包进 `dsh` 发行版（由工厂管理 `cordis.patch.yml`），客户端只需安装 `qoder-codecount` 二进制并初始化 Git Hooks，跳过本地 `cordis.patch.yml` 注入：

```bash
qoder-codecount install \
  --server "http://<内网服务端IP>:9090" \
  --token "<服务端配置的API_TOKEN>" \
  --employee-id "<本人真实工号，可选>" \
  --skip-qoder \
  --skip-dsh
```

---

## 3. `cordis.patch.yml` 写入规则与自愈机制

`qoder-codecount dsh install` 遵循以下安全规则（**绝不修改自动生成的 `cordis.yml`**）：

1. **自动解析 Node ESM 入口文件**：传入本地插件目录时，自动读取该目录 `package.json` 的 `main` 字段（默认 `index.js`），将具体文件路径写入 `cordis.patch.yml`，避免 Node ESM 目录导入报错 `ERR_UNSUPPORTED_DIR_IMPORT`。
2. **受管理区块幂等更新**：所有写入包裹在以下标记内，重复执行 `dsh install` 会原地更新，保留用户原有注释与其他插件：
   ```yaml
   # BEGIN dsh-fos-codecount (managed)
   - insert:
       - id: dsh-fos-codecount
         name: "/opt/qoder-codecount/dsh-plugin/index.js"
         config:
           cliPath: "/usr/local/bin/qoder-codecount"
           toolPrefix: "dsh:"
   # END dsh-fos-codecount (managed)
   ```
3. **兼容默认空数组 `[]`**：DSH 新建 profile 时默认 `cordis.patch.yml` 仅包含注释与一行 `[]`；安装时会自动移除独立的 `[]` 防止生成非法 YAML，卸载时若无其他配置会自动恢复 `[]`。
4. **损坏检测与一键修复**：若旧版或手工编辑导致 `cordis.patch.yml` 同时存在 `[]` 与块级列表，`qoder-codecount dsh status` 与 `doctor` 会标红提示 `invalid YAML`，重新执行一次 `qoder-codecount dsh install` 即可自动修复。

---

## 4. 常用自检与排查命令

```bash
# 查看 DSH 各 profile 的插件状态（active / inactive / invalid）
qoder-codecount dsh status

# 全面诊断（Qoder Hooks、DSH profiles、Git core.hooksPath、服务端连通性、最近 10 条 Hook 记录）
qoder-codecount doctor

# 查看本地缓存快照数与待上报队列
qoder-codecount status

# 查看本机最近 15 次提交归属明细
qoder-codecount stats

# 手动立即补发离线队列到服务端
qoder-codecount flush
```

### 排查插件未采集到代码行

1. 在 `~/.qoder-codecount/config.json` 中临时添加 `"debug_hook_log": true`。
2. 重新执行 `qoder-codecount dsh install --plugin <路径> --debug`。
3. 在一个 Git 仓库里让 `dsh` 修改文件并执行 `git commit`。
4. 检查 `~/.qoder-codecount/hook-debug.jsonl`：
   - **完全为空**：检查 `qoder-codecount dsh status` 是否指向当前正在运行的 `dsh` profile，确认 `cliPath` 有可执行权限。
   - **有报文但 `stats` 没记录提交**：运行 `qoder-codecount doctor` 检查当前仓库是否被 Husky 等仓库级 `core.hooksPath` 覆盖。
   - **有报文但 `post-tool` 为 `+0 lines`**：检查 `hook-debug.jsonl` 中 `cwd` 是否在 Git 仓库内、`tool_call_id` 在 `pre-tool`/`post-tool` 是否一致。

---

## 5. 无损卸载与回滚

```bash
# 仅移除 DSH 插件的受管理区块（不影响 Qoder 与 Git Hooks）
qoder-codecount dsh uninstall

# 完全卸载客户端（同时清理 Qoder Hooks、全局 Git Hooks 与 DSH 插件）
qoder-codecount uninstall
```

联调完成后记得关闭调试日志：将 `~/.qoder-codecount/config.json` 中的 `"debug_hook_log"` 设为 `false`，并重新执行不带 `--debug` 的 `qoder-codecount dsh install`。
