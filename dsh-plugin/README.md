# DeepSeek Harness (`dsh`) 代码归属统计插件（`dsh-fos-codecount`）

面向企业内网 **DeepSeek Harness（`dsh` / Cordis 架构）** 的独立原生插件。与 `qoder-codecount` 客户端配合，将 `dsh` Agent 的文件编辑与 Shell 变更实时写入本地 SQLite 快照池，在 `git commit` 时自动完成 AI 代码归属统计，**对现有 Qoder IDE/CLI 与服务端功能零侵入**。

## 文档导航

- **[INSTALL.md](./INSTALL.md)**：完整安装指南（单机测试、多用户 Linux 共用部署、已有 Qoder 增量接入、内网 `dsh-factory` 集成、常见排错与回滚）
- **[Rocky9.8内网DSH测试与部署说明.md](./Rocky9.8内网DSH测试与部署说明.md)**：Rocky Linux 9.8 离线包解压、校验、端到端实测与服务端联调手册

---

## 工作原理

插件在 Cordis 上注册 4 个只读观察监听器（永不拦截或修改 `dsh` 执行流，所有错误与超时默认 fail-open 放行）：

| DSH 原生事件 | 映射到 `qoder-codecount` | 说明 |
|---|---|---|
| `agent/pre-step` | `hook prompt-submit` | 每轮首次步进前采集工作区基线（兼容 `agent.session.header.{id,cwd}`） |
| `tools/pre-execute` | `hook pre-tool` | 写文件 / Shell 工具执行前拍照；**只读工具在进程内直接跳过，不拉起子进程** |
| `tools/post-execute` | `hook post-tool` | 工具执行完成后计算新增行并记入快照池，工具名默认带 `dsh:` 前缀 |
| `agent/turn-stopping` | `hook stop` | 轮次结束时清理基线并补采显式输出清单 |

> **关键设计特点**：
> - **零外部依赖、免构建**：纯 Node.js CommonJS（附 `index.d.ts` 类型声明），拷贝到离线内网即可运行（Node >= 18）。
> - **兼容 Node ESM 插件加载**：`qoder-codecount dsh install` 会自动解析 `package.json` 的 `main` 字段，将具体入口文件（如 `.../dsh-plugin/index.js`）写入 `cordis.patch.yml`，避免 `ERR_UNSUPPORTED_DIR_IMPORT`。
> - **安全处理默认 `[]` 补丁文件**：自动去除默认 `cordis.patch.yml` 中独立的空数组 `[]` 并保留注释；卸载后若无其他配置则自动恢复为合法的 `[]`。

---

## 快速开始

```bash
# 1. 注册插件到 ~/.dsh/profiles/*/cordis.patch.yml（自动解析 index.js 入口）
qoder-codecount dsh install --plugin /opt/qoder-codecount/dsh-plugin

# 2. 检查状态与健康诊断
qoder-codecount dsh status
qoder-codecount doctor

# 3. 卸载（仅移除受管理区块，保留用户原有配置；空文件自动恢复 []）
qoder-codecount dsh uninstall
```

更完整的安装场景与多用户部署方式，请直接查阅 **[INSTALL.md](./INSTALL.md)**。

---

## 插件配置项（`cordis.patch.yml`）

受管理区块统一使用 `id: dsh-fos-codecount` 与 Cordis `- insert:` 语法：

```yaml
# BEGIN dsh-fos-codecount (managed)
- insert:
    - id: dsh-fos-codecount
      name: "/opt/qoder-codecount/dsh-plugin/index.js"
      config:
        cliPath: "/usr/local/bin/qoder-codecount"
        toolPrefix: "dsh:"
        debug: false
# END dsh-fos-codecount (managed)
```

| 字段 | 默认值 | 说明 |
|---|---|---|
| `enabled` | `true` | 设为 `false` 可临时停用上报 |
| `cliPath` | `"qoder-codecount"` | `qoder-codecount` 二进制绝对路径 |
| `toolPrefix` | `"dsh:"` | 写入 `tool_name` 的前缀，便于看板区分 DSH 与 Qoder；设 `""` 可关闭 |
| `timeoutMs` | `5000` | 单次 Hook 子进程超时毫秒数，超时自动终止并放行 |
| `debug` | `false` | 设为 `true` 时输出调试日志到 stderr 或 Cordis logger |
| `extraReadOnlyTools` | `[]` | 额外需要在进程内直接跳过的只读工具名列表 |

---

## 本地测试

```bash
# 运行 DSH 插件单元测试（Node >= 18）
node --test tests/dsh_plugin.cjs

# 或在仓库根目录运行
make test-dsh

# 运行 Go 侧 DSH 安装器单元测试
go test -v ./internal/client/dsh/...
```
