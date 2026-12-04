# 开发验收记录

## 2026-12-04：HTTP 接口附带调用者 SSO Cookie

范围：HTTP 接口新增「附带调用者 SSO 登录 Cookie」开关；试调用、MCP 调用、审批执行均为调用者本人（审批为申请人）生成 `sysop_privilege_*` 三个 Cookie；仅 `yy.com` 及其子域可开启；未绑定 SSO 用户 ID 的调用者被拒绝。

已执行并通过：

- `go test -race ./... -count=1`，使用独立 `api_to_mcp_test` 数据库，平台/MCP 与 Grafana 集成测试均实际执行；新增 `TestSSOCookieForwarding` 覆盖域名边界、生成的 Cookie 经 `ssoIdentity` 原样校验通过（含中文、空格与 `+`）、固定 Cookie 保留、未绑定拒绝、未开启不附带。
- `go vet ./...`、`git diff --check`、`npm --prefix web run build`。
- 无界面浏览器 17 项通过：新增 `e2e/sso-cookie.spec.ts`（非 yy.com 地址保存被拒、yy.com 保存后重新打开仍勾选）及原有 SSO、工作台用例。

未执行：开关开启时的 MCP 与审批端到端调用（测试上游不在 yy.com 下，注入由单元测试覆盖）；真实 YY 上游联调。

截图：[编辑页桌面](screenshots/editor-desktop.png)、[编辑页手机](screenshots/editor-mobile.png)。

## 2026-12-03：YY SSO 接入

范围：完全替换本地密码登录及注册；首次按用户名精确关联旧账号并锁定 SSO 用户 ID；保留角色、禁用状态及业务数据关联，移除退出入口。部署配置与行为见 README 的 SSO 章节。

已执行并通过：

- `go test -race ./... -count=1 -json`，使用独立的 `api_to_mcp_test` PostgreSQL 数据库，183 项通过，未跳过；包含平台/MCP 和 Grafana 集成测试。
- 签名缺失、错误、篡改、小写签名、错误盐值、中文及 URL 编码、账号绑定冲突、旧认证接口移除、API 401、页面 302、受信回调源、MCP Bearer Token 兼容及禁用用户。
- `go vet ./...`、`git diff --check`。
- `npm --prefix web run build`，含 TypeScript 检查及生产构建。
- `go build -o .runtime/api-to-mcp-sso ./cmd/server`。
- 无界面 Chrome 浏览器：7 项 SSO 用例和 9 项工作台用例均有通过结果，覆盖认证先行、401 跳转、302 回调、异常重试、禁用提示、本地偏好隔离，以及配置/试调用/发布/导出/令牌/审批/Grafana 原有流程。
- 浏览器分轮执行：首轮 16 项中 12 项通过；修正登录跳转拦截、按钮定位、与主分支自动 LIMIT 行为不符的旧 SQL 断言，并将管理员长流程时限设为 120 秒。随后 SSO 7 项与管理员综合用例通过，最后单独复测 SQL 用例通过；没有重复运行其余已通过用例。SQL 修正仅涉及测试，未修改 SQL 功能。


真实 YY SSO 未联调：按用户选择先完成代码与本地验证；待提供真实 `SSO_SECRET_SALT`、`ADMIN_USERNAME`、`PUBLIC_URL`，并确认 Cookie 域及回调许可后进行。测试仅使用独立测试盐值。未提交真实账号或凭据；首轮跳转测试曾加载真实登录页，现已改为直接核对 302 响应，其他登录跳转使用模拟页面。未提交、推送或部署。

本次截图（已自行核对桌面和手机，未见溢出或重叠；长用户名单行省略并保留完整名称提示）：

- [工作台桌面](screenshots/sso-workspace-desktop.png)
- [工作台手机](screenshots/sso-workspace-mobile.png)
- [认证服务异常桌面](screenshots/sso-unavailable-desktop.png)
- [认证服务异常手机](screenshots/sso-unavailable-mobile.png)

同步：当前 `yy` 分支已 fetch 并合并检查 `origin/main`（`8182add`），无需冲突处理；未提交、未推送，待合入远端主分支。

## 历史验收：2026-11-14

日期：2026-11-14。环境：macOS、Go 1.25.1、Node.js 24、Docker PostgreSQL 17、无界面 Chrome。

## 已通过

- `go test -race ./... -count=1`，显式设置独立的 `TEST_DATABASE_URL`，PostgreSQL/MCP 集成测试实际执行，未跳过。
- `go vet ./...`。
- `go build -o .runtime/api-to-mcp ./cmd/server`。
- `npm --prefix web run build`，包含严格 TypeScript 检查和 Vite 生产构建。
- `PLAYWRIGHT_CHANNEL=chrome npx playwright test`，完整浏览器流程通过，无 JavaScript 页面异常。

## 关键行为

后端验证了成员注册与登录、注册不能提权、错误密码、成员越权访问、管理员保护、接口加密落库、持久化读取、固定值禁止覆盖、未知与空参数拒绝、大整数精度边界、路径转义、请求头换行与连接控制字段限制、JSON 请求体映射、上游白名单、超时、重定向不跟随和响应大小限制。

MCP 验证使用官方 Go SDK 客户端连接真实 HTTP 服务，完成草稿隐藏、发布后发现、工具调用、固定参数与动态参数合并、按用户隔离、停用后移除、令牌撤销后拒绝调用；停用成员会撤销其会话及令牌，重新启用也不会恢复旧令牌。

前端验证从注册开始，经 Pod 示例配置、保存、真实 HTTP 试调用、OpenAPI 导出下载、发布后的编辑锁定、个人令牌创建与撤销、工具停用、删除和退出登录。手机宽度下整页横向溢出问题已修复，参数表在自身区域内横向滚动。

## 截图

以下截图来自隔离测试后端和本地模拟的 Pod API，不代表公司真实接口的返回结果。

- [登录页](screenshots/login-desktop.png)
- [桌面编辑与试调用](screenshots/editor-desktop.png)
- [手机编辑页](screenshots/editor-mobile.png)
- [接口库](screenshots/library-desktop.png)

截图已自行核对，未见整体溢出或控件重叠。手机参数表保留局部横向滚动。

## 未执行

- 未验证公司内网真实 API；此前该地址连接超时，鉴权和响应结构尚未确认。
- 未执行完整 Docker 应用镜像构建或整栈部署；已实际运行并验证 PostgreSQL 数据库容器。
- 新仓库未配置远端、未提交或推送，也未发布外部服务。
