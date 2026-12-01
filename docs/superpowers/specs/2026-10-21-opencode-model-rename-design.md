# C6：OpenCode 里的模型改成 `local-router/<路由名>`（破坏性改动）

- 日期：2026-10-21
- 对象：实施 agent（决策 agent 起草；方向由用户确认："单独做一片，可以不用兼容目前的形式，直接准备破坏性改动"）
- 基线：`feature/gui` @ `ad72a57`（C1–C5 已提交）。继续在 `feature/gui` 上 commit，不 push、不合并 main。
- 顺序：先做 C6，再做 C7（路由页改版，`2026-10-21-route-page-redesign-design.md`）。C7 的界面直接按新名字设计，C6 先落地可以少改一遍 GUI。
- 工作方式、检查命令、底线和汇报沿用主规格 `2026-10-19-config-management-design.md`（下称"主规格"）§6、§8。
- 用词：本规格里的"路由"就是主规格里的"链接"（router.json 的 `links[]`、代码里的 endpoint）。代码标识符不改名。

## 0. 为什么要改

现在每条路由在 OpenCode 里是一个单独的提供商 `local-router-<路由名>`，地址是 `http://<data_addr>/<路由名>/v1`，下面只有一个模型，名字固定叫 `router`。于是 OpenCode 的模型选择器里，每条路由都是一个提供商，每个提供商下面都是同名的 `router`，看不出区别；接入片段里也是每条路由一份地址。

改成 OpenCode 里只有一个提供商 `local-router`，每条路由是它下面的一个模型，agent 绑定 `local-router/<路由名>`（例如 `local-router/build`）。这样选择器里一眼能看出是哪条路由；接入片段只有一个地址，新建路由只是多一个模型键。

## 1. 已定的决定

| # | 决定 | 来源 |
|---|---|---|
| C6-D1 | OpenCode 里只有一个提供商 `local-router`，地址 `http://<data_addr>/v1`。每条路由是它下面的一个模型，**模型键就是路由名**，宣告上限仍按主规格 C-D9 计算。agent 绑定 `local-router/<路由名>` | 用户 |
| C6-D2 | Core **按请求体的 `model` 字段选路由**。数据面只剩三个固定路径：`POST /v1/chat/completions`、`GET /v1/models`、`GET /healthz`。按路径选路由的代码全部删除：`ResolvePath` 的路由前缀解析、`byPath`、`PathPrefix`，以及快照里的 `path_prefix` | 决策方：路由名不在路径里了，路径只剩固定的几个 |
| C6-D3 | **不兼容旧写法**：旧地址 `/<路由名>/v1/...` 和旧模型名 `router` 都不再认，不做重定向，也不做专门的提示 | 用户 |
| C6-D4 | 请求体的 `model` 不是任何一条路由的名字时，返回 404，`error.code` 仍为 `link_not_found`（OpenCode 和现有测试都认这个码，改了没有好处），`message` 改为"ModelRouter 里没有路由 <名>，可能已被删除；新建同名路由即可恢复"。`model` 不符合路由名规则时，`message` 不回显原文，改为"ModelRouter 里没有这个路由" | 决策方；"路由"这个说法来自用户的改名决定 |
| C6-D5 | 路由名规则 `^[a-z][a-z0-9_-]{0,31}$` 不变；**去掉保留名**（`v1`、`healthz`、`api`、`control`），因为路由名不再出现在路径里 | 决策方 |
| C6-D6 | 会话身份不变：`session.IdentifyEndpoint` 的输入仍是（会话请求头，路由名，密钥），路由名就是原来的 endpoint id。所以 SQLite 里的选择、`session_bindings` 和请求记录都**不用迁移**；router.json 本来就没有 `path_prefix` 字段，也不用改 | 决策方 |
| C6-D7 | 这一片**不改用户真实的 `~/.config/opencode/opencode.json`**。真实配置的切换放到迁移用户真实配置那一步（§6），先征得用户同意，并先备份 | 用户底线（slim 计划 §1.5） |

## 2. Core 数据面

### 2.1 一次聊天请求怎么走

1. `POST /v1/chat/completions`：Host / Origin 校验、data token 鉴权、Content-Type、大小上限、并发上限、排空检查，这些和现在一样，并且都在读请求体之前或读请求体时完成。
2. `gateway.ValidateRequest` 照常做严格 JSON 校验，**去掉 `model != "router"` 的检查**，`ValidatedRequest.Model` 带出请求里的模型名。`model` 缺失或不是字符串，仍按现在的规则报错。
3. 用 `Model` 在当前视图里找路由：
   - 找到：请求日志的 `endpoint` 填上路由名；然后 `IdentifyEndpoint` → `router.Begin` → 后面全部照旧。
   - 找不到：404 `link_not_found`，`message` 按 C6-D4。不发上游，不写 `session_bindings`。
4. `router.Begin` 仍可能返回 `link_not_found`（找到路由之后、开始之前路由恰好被删）。这时 `message` 同样按 C6-D4。
5. 发往上游的请求体里，`model` 照旧换成目标的上游模型名（现在 `upstream.AssembleBody` 已经这样做）。请求里的路由名不会发给上游。

请求日志：读路径时只知道这是一次聊天请求，`endpoint` 先留空，解析出路由后再补上。校验失败或找不到路由的请求，`endpoint` 保持为空。现在 `beginRequestLog` 已经支持"先空着，后面再填"，所以不用改日志结构。

### 2.2 `GET /v1/models`

列出全部路由，按配置顺序：

```json
{ "object": "list", "data": [
  { "id": "build", "object": "model", "owned_by": "local", "limit": { "context": 262144, "output": 65536 } },
  { "id": "tester", "object": "model", "owned_by": "local", "limit": { "context": 262144, "output": 65536 } }
] }
```

没有路由时 `data` 是空数组。上限是 C-D9 的宣告值。只接受 GET，其他方法返回 405（和现在一样）。

### 2.3 其他路径

请求路径（原样的 `RequestURI`，不清理、不重定向，规则和现在一样）不是上面三个之一时：

- 格式非法（现在 `invalid_path` 拦下的那些）：仍然返回 400 `invalid_path`；
- 其他路径，包括旧的 `/build/v1/chat/completions`：404，`error.code` 为 `not_found`，`message` "the requested path is not available"。不读请求体，不发上游。

鉴权顺序不变：除 `/healthz` 外，先验 data token，再判断路径。没有带 token 的请求，不管什么路径都是 401，不泄露哪些路径存在。

### 2.4 要删掉的东西

- `configured.RequestContext` 里的 `PathPrefix`，`RoutingGraph` 的 `byPath`、`prefixRE` 和保留名检查，`EndpointSpec.PathPrefix`（`router_view.go` 里填 `"/" + l.ID` 的那一行）。
- `credentials.ValidLinkID` 和 `configured/graph.go` 的保留名列表：路由名只检查正则。
- `serveConfigured` 里按路径拆出链接名、再判断 `link_not_found` 的那段。
- 快照 `EndpointConfig.path_prefix`（`routing_snapshot.go`、`routing_snapshot_validation.go`、`control/decode_metadata.go` 里的路径检查）。
- **保留**：schema 3 的读取（只给 `router migrate` 用）里 `path_prefix` 必须等于 `/<id>` 的检查。这是旧配置的输入格式，和数据面无关。

`api_version` 仍是 3。去掉 `path_prefix` 对旧 GUI 是不兼容的，但 GUI 和 Core 在同一个仓库里一起发布，没有别的 v3 客户端（TUI 这一版本来就连不上 v3）。

## 3. `router integrate opencode --print`

输出改为只有一个提供商：

```json
{
  "$schema": "https://opencode.ai/config.json",
  "provider": {
    "local-router": {
      "npm": "@ai-sdk/openai-compatible",
      "name": "ModelRouter",
      "options": { "baseURL": "http://127.0.0.1:8787/v1", "apiKey": "{file:/绝对路径/data-token}" },
      "models": {
        "build":  { "name": "build",  "limit": { "context": 262144, "output": 65536 } },
        "tester": { "name": "tester", "limit": { "context": 262144, "output": 65536 } }
      }
    }
  }
}
```

- 模型键和 `name` 都是路由名，按配置顺序输出。**不写模型的 `id` 字段**，让 OpenCode 把模型键当成请求里的 `model` 发出来（§5.1 先确认）。
- 没有路由时照常输出，`models` 是空对象。
- data token 仍然只以 `{file:…}` 引用的方式出现，不写 token 本身。
- `integrate` 仍然不修改任何 OpenCode 文件（没有 `--print` 时仍然报错退出）。

## 4. GUI（只改名字相关的几处，页面改版在 C7）

- `Links.vue`：去掉"地址"那一行和复制地址的按钮；"OpenCode 模型"改为 `local-router/<路由名>`，复制按钮复制这个字符串。
- `LinkForm.vue`：地址预览改为"OpenCode 里的模型：local-router/<名字>"。`ConfigEditor` 不再需要 `dataAddr`。
- `useConfiguration.ts` 新建路由后的提示：改为"……把片段合并进 opencode.json，再把要用这条路由的 agent（一个或多个）绑定到 `local-router/<名>`，然后重启一次 OpenCode。之后切换无需重启。"新建或删除路由后，片段里的模型列表会变，所以提示里要写明"重新复制片段"。
- `Overview.vue` 里显示 `path_prefix` 的地方改为显示 `local-router/<路由名>`。
- `control/api/decode.ts`、`schema.d.ts`：去掉 `path_prefix` 和相关检查。`config-client.ts` 的 `validLinkID` 去掉保留名。
- 页面上"链接"这个词这一片先不动，C7 统一改成"路由"。只有 Core 返回的 `link_not_found` 文字在这一片就改成"路由"。

## 5. 测试和真实使用

**运行 OpenCode 的测试一律不改任何 OpenCode 配置文件**（用户 2026-10-21 定的规矩，执行 agent 自己跑测试时也必须遵守，不只是写给用户跑的命令）：不改用户的 `~/.config/opencode/opencode.json`，也不改任何项目目录里的 `opencode.json`（包括 `router-lab/project/opencode.json`）。测试用的配置写成单独的文件，放在 `router-lab/opencode-config/` 下，只靠环境变量让 OpenCode 读它：

```sh
OPENCODE_CONFIG=<router-lab 的绝对路径>/opencode-config/c6.json OPENCODE_DISABLE_PROJECT_CONFIG=1 \
  opencode run --dir <测试项目的绝对路径> -m local-router/build "hi" < /dev/null
```

- 决策方读过本机 OpenCode 1.18.35 的源码：配置按"全局配置 → `OPENCODE_CONFIG` 指的文件 → 项目里的 `opencode.json`"的顺序合并，后面的覆盖前面的；`OPENCODE_DISABLE_PROJECT_CONFIG=1` 跳过项目里的 `opencode.json`；设了 `OPENCODE_CONFIG` 时，OpenCode 也不会去补写全局配置文件。全局配置照样会被读到（只读，不改），所以测试配置文件里要把顶层的 `model`、`small_model`（生成标题、摘要用）和用到的 agent（至少 `general`、`explore`、`build`、`plan`）都指到测试路由，免得标题请求或子 agent 按全局配置走到别的提供商、花真钱。
- 测试项目目录仍要是 git 仓库（原因见 `router-lab/README.md`），里面不放 `opencode.json`。
- 不读、不写 `auth.json`。

### 5.1 先确认 OpenCode 发的是模型键（费用 ¥0，第一步做）

改代码之前，先确认 OpenCode 1.18.35 用 `@ai-sdk/openai-compatible` 时，请求体的 `model` 就是 `models` 里的键。分两步：

1. **读源码**：在本机安装的 OpenCode 里，找到它把配置里的模型键变成请求里 `model` 的那段代码（模型条目有 `id` 字段时用 `id`，没有时用键），把文件和行号写进汇报。
2. **实测一次**（执行 agent 现在没有运行 `opencode` 的权限，见 `router-lab/README.md` "权限已撤销"，所以这一步**由用户来跑**，或者用户当场同意"只允许一次"）：
   - 实施方准备一个只记录请求、不转发的本地假服务（放在 `router-lab/` 下），地址 `http://127.0.0.1:<端口>/v1`，返回一段固定的流式回复；
   - 写测试配置 `router-lab/opencode-config/c6.json`：只有提供商 `local-router`，指向这个假服务，模型 `build`，用到的 agent 都指到 `local-router/build`；
   - 测试项目目录用一个新的空 git 仓库 `router-lab/project-c6/`（不放 `opencode.json`）；
   - 给出一条可以直接复制运行的命令，写法按本节开头（`OPENCODE_CONFIG` 加 `OPENCODE_DISABLE_PROJECT_CONFIG=1`）；
   - 看假服务记下的请求：路径是 `/v1/chat/completions`，`model` 是 `build`。

两步的结论不一致，或者不是"路径 `/v1/chat/completions`、`model` 等于模型键"，**先停下来汇报**，不要按猜测改。实测还没跑时，可以先按源码结论写代码，但汇报里要写明"实测未跑"。

### 5.2 自动测试

改写现有的测试和夹具（列在 §7），并新增：

- 两条路由走同一路径，按请求里的 `model` 分别命中各自的路由、当前目标和假上游；上游收到的是上游模型名，不是路由名。
- 未知的 `model` → 404 `link_not_found`，`message` 带路由名；不符合路由名规则的 `model`（含大写、超长、`../`、控制字符）→ 同样 404，`message` 不含原文；这两种都没有上游请求，也不写 `session_bindings`。
- `model: "router"`：没有叫 `router` 的路由时得到 404 `link_not_found`；有的话就路由到它。
- 旧路径 `/build/v1/chat/completions`、`/build/v1/models` → 404 `not_found`，没有上游请求；不带 token 时是 401。
- `/v1/models`：多条路由按配置顺序列出，上限是 C-D9 的宣告值，和当前模型无关；没有路由时 `data` 为空。
- 保留名不再保留：可以建名为 `api`、`v1` 的路由，并且能用 `model: "api"` 请求到。
- 热发布：PUT 新增一条路由后，马上能用它的名字请求；删除后马上得到 404 `link_not_found`；删掉再建同名路由，旧会话的新消息按新路由走（主规格 §3.1 的现有测试改成新的请求方式）。
- 升级不丢会话：用 C5 版本写出的数据库夹具（含 `session_bindings`），升级后同一会话头、同一路由名的续请求仍钉在原来的目标上。
- 请求日志：找不到路由的请求 `endpoint` 为空，找到的填路由名；日志里没有请求体。
- `integrate`：输出只有一个 `local-router` 提供商，模型键和顺序正确，`apiKey` 是 `{file:绝对路径}`，没有 token 本身。

检查命令：`go run ./scripts/verify fast`，**加跑** `go run ./scripts/verify race`（请求路径的顺序变了）；根目录 `bunx tsc --noEmit -p tsconfig.json`；`apps/gui` 的 `bun run check`、`bun run build`；Rust 没有改动时不用跑 cargo。

### 5.3 真实使用（只用假上游，费用 ¥0）

1. 用 `c4-trial` 起一个只有假上游的试用环境（和 C5 的真实使用一样；它自带 `build`、`implementer`、`tester` 三条路由）。GUI 里每条路由显示 `local-router/<名>`；复制的接入片段是合法 JSON，只有一个提供商。
2. `curl` 分别用 `"model": "build"` 和 `"model": "tester"` 请求试用 Core 的 `/v1/chat/completions`，假上游各自收到对应目标的上游模型名；`"model": "nope"` 得到 404 `link_not_found`；旧路径 `/build/v1/chat/completions` 得到 404 `not_found`。
3. 另写一份测试配置 `router-lab/opencode-config/c6-trial.json`，指向试用 Core 的数据地址（`apiKey` 用试用环境的 data token 文件，`{file:…}` 引用），由用户（或用户当场同意一次）按本节开头的写法运行 `opencode run`，发一条消息；GUI 实时路由页能看到这个会话。
4. 在 GUI 里切换 `build` 的提供商，用同样的环境变量再发一条消息（`opencode run -s <会话 id> …`），走新的提供商，不用改配置。
5. 第 3、4 步如果用户这次不跑，汇报里写"未跑"，不算失败。
6. 试用结束后 `c4-trial stop`，确认没有残留。router-lab 里原有的 `core/` 和各个备份目录不动。
7. `router-lab/project/opencode.json`（现在指向 `local-router-lab/router`）**不改**。决策方 2026-10-21 已经建了 `router-lab/opencode-config/lab.json`（还是旧命名，顶层 `model`、`small_model` 和四个 agent 都已覆盖），并把 `router-lab/README.md` 的用法改成环境变量写法。C6 把 `lab.json` 改成单一提供商 `local-router` 和 `local-router/lab`，README 里的模型名同步改掉。这一片不用它发真实请求（`lab` 的目标是真实的 opencode-go）。

## 6. 不做

- **不改用户真实的 opencode.json**。（更正，2026-10-21 C6 验收时查到：用户的全局 opencode.json 现在已经没有任何 `local-router` 条目，`general`、`explore` 都没有接 ModelRouter；10-18 的备份里才有 `local-router-main`。只数了字符串，没读内容。）以后要把 agent 接进 ModelRouter，是单独一步，先征得用户同意：退出 OpenCode → 备份 opencode.json → 合并新的 `local-router` 片段，把要用的 agent 绑到 `local-router/<路由名>` → 启动 OpenCode。
- 不兼容旧地址和旧模型名，不做重定向，不做"地址已改"的专门提示（C6-D3）。
- GUI 里把"链接"改称"路由"、页面改版：C7。
- `apps/tui`：不动（`git diff --stat fe3e370 -- apps/tui` 仍为空）。

## 7. 要改的现有文件（实施方以 grep 为准）

写死旧地址、`"model": "router"` 或 `local-router-` 的地方：

- Go：`internal/app/integrate.go`、`internal/app/serve.go`、`internal/app/dispatch.go`（`linkNotFoundMessage`）、`internal/gateway/request.go`、`internal/configured/{path,graph,routing_graph,view}.go`、`internal/credentials/router.go`（`ValidLinkID`）、`internal/app/{router_view,routing_snapshot,routing_snapshot_validation}.go`、`internal/control/decode_metadata.go`。
- Go 测试：`internal/configured/{path_test,routing_graph_test}.go`；`internal/app/{task13_policy,continuation,dispatch,hot_log,c2_cache_anchor,c1_integrate,task10_fix1,configured_serve}_test.go`；`tests/integration/{security,tui_restart_isolation,hot_switch,configured_endpoints,c2_api,fault,router}_test.go`；`tests/platform/configured_package_test.go`；`tests/probe/manifest_test.go`。
- 夹具：`tests/fixtures/wire/{go,openrouter,openai-compatible}/*.json`、`tests/fixtures/profiles/manifest.json`。
- GUI：`apps/gui/src/pages/{Links,Overview}.vue`、`apps/gui/src/components/{LinkForm,ConfigEditor}.vue`、`apps/gui/src/composables/useConfiguration.ts`、`apps/gui/src/control/{config-client.ts,api/decode.ts,api/schema.d.ts}`，以及 `apps/gui/src/dev/` 下的试用探针脚本。
- 脚本：`scripts/smoke/`（`package-smoke.sh`、`package-smoke.ps1`、`console/`）、`scripts/live_opencode/`、`scripts/pkgbuild/` 里写死请求路径或模型名的地方；仓库外的 `router-lab/c4-trial-tools/workload.py`（试用的流量脚本，按新路径和 `model` 发请求）。
- 文档：`README.md` 和接入、快速上手说明里的 OpenCode 配置示例。`evidence/` 下的历史记录**不改**，那是当时的证据。

## 8. 汇报

沿用主规格 §8：跑了什么命令、结果是什么、哪些没跑。§5.1 的实测结果单独写一句（OpenCode 发出的路径和 `model` 原样贴出来）。
