# Qoder CodeCount — 企业内网 AI 代码归属统计系统

面向内网环境的 Qoder CN IDE 和 CLI。客户端结合工具事件、工作区快照、暂存区和 Git 提交差异，区分 Agent、行内补全与人工及未识别的新增代码。默认忽略空行。

## 0.3.11 统计口径与升级

`qoder-codecount stats` 只读取本地 SQLite 中的最近有效提交，不扫描 Git 仓库、不上报。执行 `git reset` 等操作后，最近失去分支引用的提交可能暂时仍在列表中。后台上报会进行校正，也可运行 `qoder-codecount flush` 手动校正并补发队列。

本版在同一次 Hook 内复用 Git 查询结果，单批 IDE 补全按目录查找仓库。只读工具跳过数据库初始化。客户端首次打开旧库时在事务内升级表结构，后续按版本跳过迁移。连续两次请求遇到传输错误时，本轮上报提前结束，未发送记录保留在队列中，待下次后台上报或手动运行 `qoder-codecount flush`。

看板、本机 `stats` 和趋势图按提交新增行统计。三类占比共用同一个分母，即筛选范围内所有有效提交新增的非空行数。没有新增行时显示「—」。

| 来源 | 计入的行 |
|---|---|
| Agent 参与 | 纯 Agent 生成行 + 生成后仍能追溯来源的修改行。看板同时列出两部分行数 |
| 人工及未识别 | 无法匹配 Agent 或补全证据的行，包括手写、漏采或大幅重写。保留兼容字段 `human_pure` |
| 行内补全 | Tab / NES 补全及其修改行，包括启用的补全推测。补全不计入 Agent |

例如，提交 100 行，纯 Agent 生成 40 行，Agent 生成后员工修改 10 行，补全 5 行，其余 45 行无匹配证据。看板显示 Agent 50%、人工及未识别 45%、补全 5%。旧 API 中 AI 总占比含补全，本例为 55%。

- 日期按提交时间（UTC）筛选。默认查询有效提交，勾选主干筛选后只统计 GitLab 标记合入的提交。后续删除或普通 revert 不冲销已统计的历史新增量。没有最终差异的 GitLab Squash 按已知源提交估算，可能包含中间版本。
- 生成入库率已从看板移除。客户端默认不采集新的未提交生成事件，正常提交与改写优先上报。旧队列中的生成事件若遇服务端 404 会保留在失败队列，可在服务端升级后通过 `qoder-codecount flush --retry-failed` 重试。
- 如需诊断旧版生成事件，可在客户端配置 `"enable_generation_tracking": true`，并在总览 API 指定 `include_generations=1`。该模式上报行 ID、生成时间、仓库、分支、员工号及 Git 身份，未提交源码不会随生成事件上传。多轮重写可能重复计入生成量，缺少最终差异的 Squash 无法验证实际保留行，请勿用于考核。
- 发行文件统一从 `dist/` 顶层取用。从 0.3.8 至 0.3.10 任一版本升级只需更新客户端。更早版本升级前请备份数据库，更新服务端以启用新版看板。客户端需重新运行安装器，更新 Git 钩子及 IDE 扩展。旧版漏采的来源无法自动回填。
- 安装全局钩子需要 Git 2.9 或更高版本。若旧客户端安装时提示 `unknown option show-scope`，直接重新运行 0.3.11 安装脚本即可。
- Git 2.36+ 使用 `--remerge-diff` 识别双父合并中额外新增的代码。只删除冲突标记的合并不计入提交数。Git 不支持该选项时跳过合并提交本身，保留各分支上报的原始提交。多于两个父提交的合并也会跳过。

### 归属证据与边界

- Edit / MultiEdit 统一处理 CRLF 和 LF。缩进差异、重复语句等场景会对照工具声明与实际差异，限制同文件并发编辑时的误判。明确空输出、失败且无写入清单的事件不计入 Agent。
- 先暂存后编辑时，提交旧版不会消耗新版快照。同一分支原子保存、先提交其他文件后仍可识别 AI 修改。路径还原通过 `post-checkout` 清理已恢复干净的文件，清理前检查最近 8 条 stash。未装钩子、工具缺失补丁及完全相同的手工重输仍可能造成误判。
- Git 来源继承依赖明确操作关系。缺少 `CHERRY_PICK_HEAD` 时，支持核实 `git cherry-pick -x` 提供的来源 SHA 与补丁。无法验证来源的 `cherry-pick -n`、`git am` 和网页操作可能漏计。仅补丁相同不会触发继承。服务器按仓库追溯迟到的 cherry-pick、改写和 GitLab Squash 来源。
- 校正主干强推需要 Push Webhook、GitLab API 和可访问的前后提交，移除标记前核对实时分支头。漏收事件或历史缺失会影响主干统计。
- 文件编辑和 Shell 事件优先按会话及调用 ID 配对。如果仅一侧缺少调用 ID，限同仓库、同会话、同类型且十分钟内只有一个候选时回退；文件编辑还必须匹配同一文件。不同的非空 ID 不互相匹配。

- Agent 编辑按工具调用前后的实际差异记录。缺少配对 PreToolUse 且没有可信 Prompt 基线时，不将工作区相对 HEAD 的全部差异当作 AI。工具内提交会排除调用前已暂存或已在工作区的内容。
- 默认只统计本次提交。若要将员工跨普通提交修改的 AI 行记为「AI 修改」，在客户端配置中设置 `"enable_cross_commit_blame": true`。只回查替换块中被删除行的 `git blame` 和本机提交记录，支持追溯原文件名。历史缺失、浅克隆、超出回查预算或改写幅度太大时仍可能计为人工。
- `Stop` 仅补采有同一会话 Prompt 基线且明确报告的输出文件，跳过本轮已采集的文件。可识别 `edited_files`、`modified_files`、`changed_files`、`written_files` 数组（包括 `tool_response`、`tool_result` 中的数组）。仅有 Prompt 和 Stop、无文件信息的版本需要依赖 IDE 扩展或工具 Hook；不再把整个工作区视为 AI。
- Shell 优先采用明确输出清单；无输出清单的脚本仍依赖成对 Hook 间的文件差异，并行人工操作有误归属风险。包含显式 `&& git commit` 等复合命令时，Git Hook 使用同一仓库、相同父提交、十分钟内唯一匹配的调用基线。脚本内部隐藏的提交不一定可识别。经常并行操作时，可在本机配置中设置 `"strict_shell_outputs": true`，仅接受有明确输出路径的 Shell 变更；这会关闭工具内提交推断，也可能漏计未报告路径的脚本。
- IDE 普通变更事件默认启发式判断，在行明细标记为「补全推测」。需要严格采集时，将 IDE 设置 `qoderCodecount.inferCompletions` 设为 `false`，并配置 `qoderCodecount.logWatchPath` 指向提供结构化接受记录的日志。没有接受记录时会漏计补全。未收到撤销事件的外部操作无法可靠识别。旧版 `agent_active_window_ms` 不再整文件抑制 Tab 事件。
- GitLab 已配置 API 时，空差异按零行处理；查询失败或差异被裁剪时返回 502，保留原提交，需重试 Webhook。未配置 API 且没有传入最终差异时，只能累计已知源提交作为估算，不代表最终保留行数。

---

## 架构总览

| 组件 | 目录 | 说明 |
|---|---|---|
| 归属与 diff 引擎 | `pkg/attribution`, `pkg/model` | 空白/缩进归一化、SHA256 行指纹、LCS 差异提取、两阶段三分类引擎 |
| 客户端 CLI & 安装器 | `cmd/qoder-codecount`, `internal/client` | Go 单二进制（`CGO_ENABLED=0`，纯 Go SQLite），负责 Qoder Hooks、链式 Git Hooks、离线重试队列 |
| 服务端 & 统计看板 | `cmd/qoder-codecount-server`, `internal/server` | Go 单二进制 + SQLite + GitLab Webhook 对账 + 内嵌零 CDN 统计看板 |
| IDE 补全扩展 | `ide-extension` | Qoder CN IDE 轻量扩展（`extensionKind: ["workspace"]`），自动适配 Windows 本地及 Linux Remote SSH |

---

## 快速构建（支持交叉编译）

```bash
# 运行全部单元测试与真实 Git 端到端测试（含 amend / rebase / cherry-pick / GitLab Squash）
make test

# 编译 Windows + Linux (amd64/arm64) + macOS 全平台二进制到 dist/
make build-release

# 统一构建客户端、服务端、VSIX 和离线包，生成并校验 SHA256SUMS
# 需要本地已安装的 TypeScript 依赖和 vsce、zip、unzip、tar、shasum
make release

# 编译 IDE 补全扩展（如需打 .vsix 包执行 make package-vsix）
make build-ide
node --test tests/ide_events.cjs  # 用模拟文档事件测试编译后的 IDE 扩展
```

---

## 内网部署指南

### 1. 启动内网统计服务端

内网完整包 `dist/qoder-codecount-bundle.tar.gz` 包含明文服务端配置，仅限管理员保管。解压后进入包目录执行 `bash ./start-server.sh` 即可启动，默认监听 `:9090`。员工仅使用 `dist/qoder-codecount-client.zip`。本机的 `scripts/server.env` 已加入 Git 忽略列表，`make release` 会把它复制到管理员包。凭据变更时请同步核对两个客户端安装脚本。

如需单独启动服务端，将 `dist/qoder-codecount-server-linux-amd64` 拷贝到内网服务器即可直接运行（无需安装数据库、无外部依赖）：

```bash
./qoder-codecount-server-linux-amd64 \
  --listen :9090 \
  --db /var/lib/qoder-codecount/server.db \
  --token "your-internal-upload-token" \
  --gitlab-secret "your-gitlab-webhook-secret" \
  --gitlab-url "http://gitlab.internal" \
  --gitlab-token "glpat-xxxx"   # 可选：用于 GitLab MR Squash 时自动拉取源 commit 列表
```

启动后浏览器访问 `http://<server-ip>:9090/`，默认免密查看看板，刷新无需重新登录。CSV 导出包含符合全局筛选条件的全部提交（UTF-8 BOM），不受列表分页限制。生产部署请使用 HTTPS 反向代理。

- 非回环监听必须配置 `--token` / `CODECOUNT_API_TOKEN`，供客户端上报使用；建议生产环境同时配置独立的 `--admin-token` / `CODECOUNT_ADMIN_TOKEN` 专门用于看板手动作废提交（未配置 `--admin-token` 时兼容沿用 `--token`）。无口令开发测试只能显式监听 `127.0.0.1:9090` 等回环地址。
- 只有显式设置 `--read-token` 或 `CODECOUNT_READ_TOKEN` 才要求看板读取口令。免密模式下所有能访问服务的人都可查看逐行源代码和导出 CSV，请限制在可信内网。已配置读取口令的旧部署请移除上述两项后重启以启用免密。启用上报口令时必须另配 `--gitlab-secret` 才能接收 GitLab 事件。
- 新报告不再传输 `repo_url`，旧队列补发时也会剔除该字段。升级不会清除旧数据库和备份；若历史地址中含凭据，请轮换凭据并按组织要求处理历史数据。

### 2. 配置 GitLab Webhook（推荐，解决 Web Squash / 最终合入口径）

在 GitLab 群组或项目 **Settings → Webhooks** 中添加：
- **URL**: `http://<server-ip>:9090/api/v1/webhooks/gitlab`
- **Secret token**: 与服务端 `--gitlab-secret` 一致
- **Trigger**: 勾选 **Push events** 与 **Merge request events**

仅向项目默认分支合入的事件标记为主干；未提供默认分支时才回退到 `main` / `master`。普通 Merge 保留已有作者和工号。仅在 `object_attributes` 提供 `squash: true`、`squash_on_merge: true`、`squash_commit_sha` 或自定义事件提供 `merge_unified_diff` 时执行 Squash 对账。`source_commit_shas` 单独出现不代表 Squash。未配置 API 时应提供完整源提交列表，否则只能识别事件中已知的提交。

### 3. 员工端一键"零感知"安装（Windows & Linux 通用）

将对应平台的 `qoder-codecount` 二进制（及可选 `qoder-codecount-ide.vsix`）放入 PATH（如 Linux `/usr/local/bin/qoder-codecount`，Windows `C:\Tools\qoder-codecount.exe`），执行一次即可：

```bash
# Linux / macOS
qoder-codecount install \
  --server http://codecount.internal:9090 \
  --token "your-internal-upload-token" \
  --employee-id "E10086"

# Windows PowerShell
qoder-codecount.exe install `
  --server http://codecount.internal:9090 `
  --token "your-internal-upload-token" `
  --employee-id "E10086"
```

安装器自动完成以下配置（可随时通过 `qoder-codecount uninstall` 无损还原）：
1. 自动向 `~/.qoder-cn/settings.json`（支持 `QODERCN_CONFIG_DIR` 与 `~/.qoder/settings.json`）注入 `PreToolUse` / `PostToolUse` Hook，保留用户原有配置。
2. 安装受管理的全局 Git Hooks，转发项目原有的 `pre-commit`、`commit-msg`、`pre-push` 等常规钩子，保留参数、标准输入和失败退出码。仅统计工具自身失败时放行。支持旧安装目录的等价路径及仅配置邮箱等信息的 `includeIf`。会检查嵌套及未激活的条件配置；发现其他 `core.hooksPath`、循环引用或无法解析的配置时拒绝覆盖，可用 `--skip-git` 跳过并手工接入。仓库级 `core.hooksPath`（包括 Husky）仍优先，需另行接入统计。特殊服务端钩子 `push-to-checkout`、`proc-receive` 及自定义钩子不由转发器处理，请保留独立路径。
3. 如检测到同目录或 `--vsix` 指定的 `.vsix` 文件，自动为 Qoder CN IDE 安装补全统计扩展。

> **Linux Remote SSH 场景提示**：员工通过 Windows Qoder CN IDE 连接 Linux 开发机时，请在 Linux 开发机上执行 `qoder-codecount install`；由于扩展声明了 `"extensionKind": ["workspace"]`，补全插件会自动运行在 Linux 远端并直接调用 Linux 上的 `qoder-codecount`。

---

## 常用运维命令

```bash
qoder-codecount status        # 查看当前配置、本地缓存 AI 行数、待上报队列数
qoder-codecount stats         # 查看本机最近 15 次有效提交的 Agent、人工及未识别、补全明细
qoder-codecount flush         # 校正近期失去分支引用的提交并补发队列
qoder-codecount uninstall     # 卸载 Qoder Hooks 与全局 Git Hooks
```

### 现场调试 Qoder Hook JSON 格式

若公司内网 Qoder CN 版本升级导致 Hook JSON 字段名变化，可在 `~/.qoder-codecount/config.json` 中将 `"debug_hook_log": true` 打开，原始 stdin JSON 会记录到 `~/.qoder-codecount/hook-debug.jsonl` 便于排查。
