# qoder-codecount-dsh — DeepSeek Harness (`dsh`) 原生归属统计插件

面向企业内网 DeepSeek Harness（`dsh` / Cordis 架构）的独立原生插件。与 `qoder-codecount` 客户端配合，将 `dsh` Agent 修改的文件与 Shell 工具变更实时写入本地 SQLite 快照池，在 `git commit` 时自动完成 AI 代码归属统计，**对现有 Qoder IDE/CLI 功能零侵入**。

## 工作原理

插件在 Cordis 上注册 4 个只读观察监听器（永不拦截或修改 `dsh` 执行流，所有错误与超时默认 fail-open 放行）：

| DSH 原生事件 | 映射到 `qoder-codecount` | 说明 |
|---|---|---|
| `agent/pre-step` | `hook prompt-submit` | 每轮首次步进前采集工作区基线 |
| `tools/pre-execute` | `hook pre-tool` | 写文件/Shell 工具执行前拍照；**只读工具在进程内直接跳过，不拉起子进程** |
| `tools/post-execute` | `hook post-tool` | 工具执行完成后计算新增行并记入快照池，工具名默认带 `dsh:` 前缀 |
| `agent/turn-stopping` | `hook stop` | 轮次结束时清理基线并补采显式输出清单 |

## 零构建与离线运行

插件采用零外部依赖的纯 Node.js（CommonJS + `index.d.ts` 类型声明），**无需 `npm install` 或编译步骤**，拷贝 `dsh-plugin/` 目录到内网即可直接被 `dsh` 加载（要求 Node >= 18）。

运行插件单元测试：

```bash
node --test tests/dsh_plugin.cjs
# 或在根目录执行
make test-dsh
```

## 接入方式

### 方式一：使用 `qoder-codecount dsh` 独立命令（推荐）

```bash
# 仅安装/配置 DSH（不影响已有 Qoder 或 Git Hooks 配置）
qoder-codecount dsh install --plugin /path/to/Qoder_codecount/dsh-plugin

# 如需指定某个 profile（默认自动扫描 ~/.dsh/profiles/*）
qoder-codecount dsh install --plugin /path/to/Qoder_codecount/dsh-plugin --profile headless

# 查看 DSH 适配状态
qoder-codecount dsh status

# 无损卸载（仅删除受管理区块，保留用户其他 cordis.patch.yml 配置）
qoder-codecount dsh uninstall
```

### 方式二：手动编辑 `cordis.patch.yml`

在 `~/.dsh/profiles/<profile>/cordis.patch.yml`（或 `$DSH_HOME/profiles/<profile>/cordis.patch.yml`）中追加：

```yaml
- insert:
    - id: qoder-codecount-dsh
      name: "/abs/path/to/dsh-plugin"
      config:
        cliPath: "/abs/path/to/qoder-codecount"
        toolPrefix: "dsh:"
        debug: false
```

## 内网联调排查

1. 将插件配置中的 `debug: true` 打开，并在 `~/.qoder-codecount/config.json` 中设置 `"debug_hook_log": true`。
2. 在 `dsh` 中执行一次文件编辑和一次 `git commit`。
3. 检查 `~/.qoder-codecount/hook-debug.jsonl` 确认收到的 JSON 字段，并运行 `qoder-codecount doctor` 与 `qoder-codecount stats` 验证统计结果。
