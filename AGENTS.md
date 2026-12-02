# AIQuotaGlass — Agent 项目上下文

Windows 桌面悬浮工具:多厂商 AI 套餐/API 用量定时自动刷新与阈值告警。透明玻璃拟态、无边框、置顶、贴边吸附,不遮挡工作区。首厂商为 **OpenCode Go**。

## 技术栈
- Go 1.25 (go.mod `go 1.25.0`,工具链自动切到 go1.25.12) + Wails v3 `v3.0.0-alpha2.119`(锁定版本)
- 前端:原生 TypeScript + Vite + `@wailsio/runtime`,无框架依赖
- 桌面:WebView2(Windows),无边框 + `BackgroundTypeTransparent` 透明窗口

## 常用命令

```powershell
# (可选) 本机磁盘空间紧张时，可用环境变量把 Go 缓存 / wails3 CLI / 运行数据
# 目录重定向到其他分区，例如:
# $env:GOPATH='D:\gocache'; $env:GOMODCACHE='D:\gocache\pkg\mod'
# $env:GOCACHE='D:\gocache\build'; $env:GOTMPDIR='D:\gocache\tmp'
# $env:PATH="D:\gocache\bin;$env:PATH"          # wails3 CLI
# $env:AQUOTA_CONFIG_DIR='D:\aiquotaglass\data' # 运行时:配置+WebView2数据

# 构建(生产,输出 bin\aiquotaglass.exe)
wails3 build
# 开发热重载
wails3 dev
# 后端编译/静态检查(不打包前端)
go build -o bin\debug.exe .
go vet ./...
go test ./...
```

## 架构地图

```
main.go                     入口;窗口配置(Frameless+AlwaysOnTop+透明+禁缩放);托盘(关闭隐藏,菜单: 显示/刷新/退出)
app.go                      AppService —— 前端绑定的唯一服务(setup 内部连接);
                            OpenSettings/CloseSettings 管理设置弹窗窗口
internal/config/            配置:JSON 持久化,DPAPI 加密 cookie,AQUOTA_CONFIG_DIR
internal/providers/         Provider 接口 + opencode-go(Console 内部 JSON API:go/status + usage/summary) + zhipu/kimi/minimax(API Key 查询) + sensenova(账号密码 OAuth 自动登录) + electronhub(主 Key 查 /user/me 近 7 天统计,无限窗口 Percent -1) + ctyun(天翼云账号密码自动登录,网关签名 Web-Signature) + deepseek/openrouter(余额型,100 单位参考线) + new-api/sub2api(中转面板 total 额度) + xiaohuanxiong(商汤小浣熊积分,xhx_token JWT 查询,10000 积分参考线) + teleagent(电信星辰智能体积分,双模式:手动 x-token / 账号密码自动登录 teleagent_login.go,积分池真实总额窗口,缺池数据回退 10000 参考线)
internal/scheduler/         定时刷新(防重入,可停/重启/立即执行)
internal/notify/            Windows 通知(Shell_NotifyIconW 气球,无 PowerShell 子进程)
internal/edge/              贴边吸附(按窗口所在显示器 workarea + SetWindowPos, 10px 阈值)
snap_*.go / window_adapter.go  OS 专属胶水(platform-tagged)
frontend/                   玻璃拟态 UI;src/main.ts 双窗口模式,public/style.css
```

## 关键约定(改代码前必读)

- **Wails 绑定**:只有 `AppService` 的**导出**方法进入 `frontend/bindings`。接口类型参数无法 JSON 序列化——`setup` 必须小写。新增绑定方法 = 导出方法,参数/返回值用可 JSON 类型。
- **前端调用**:`import { AppService } from "../bindings/aiquotaglass"`(绑定是模块,不是类);事件用 `@wailsio/runtime` 的 `Events.On`。
- **事件协议**(后端→前端):`usage:loading`({configVersion,roundId,providerIds})、`usage:update`({configVersion,roundId,results})、`usage:complete`({configVersion,roundId,changedProviderIds,providerIds,changedAt})、`usage:alert`({provider,window,percent,threshold})、`config:saved`({version,roundId,config})。`configVersion` 屏蔽配置切换前后的异步事件,`roundId` 丢弃旧轮次; 卡片位置只在 `usage:complete` 后按整轮活动变化排序。`changedAt`(providerId→unix 秒)供前端显示"最近活跃时间"徽标。`Result.errorInfo`({method,url,statusCode,body})携带失败请求的状态码与截断响应体;请求出错时卡片只把名称前状态圆点变红(`data-dot-more`),**配额/明细保持最后一次有值状态**(前端 `upsertProvider` 与后端 `upsertResult` 都做保留合并),点击红点打开请求信息弹窗(数据从 `results` 按 providerId 取,不经闭包,渲染重建安全),弹窗含错误文案/方法/URL/状态码/时间/响应体。变化判定 = **消耗增长**(`quotaUseChanged`):窗口 `Percent` 增大、或可用明细的 `Requests/Cost/TodayCost/PeriodCost` 增大,才触发置顶排序与活跃徽标;窗口重置(Percent 回落)、倒计时增减/重启、`Status` 翻转、限额调整、请求错误进入/恢复、`CacheHit` 单独波动、明细元数据变化均**不**计为活动(被动变化不置顶,防 idle 账号在滚动周期被异常提前)。忽略描述字段。可选明细查询失败时沿用上一份有效明细基线,不把空明细误判为额度变化。
- **双窗口**:主窗口为悬浮小窗;`AppService.OpenSettings()` 懒创建设置弹窗(`URL: /?settings=1`),`CloseSettings()` 关闭。前端用 `location.search` 判断 `?settings=1` 进入设置模式(隐藏 widget、显示 `.settings-win`)。事件全局广播,两窗口都能收到。
- **托盘/关闭行为**:主窗 ✕ 按钮 = `HideToTray()`(隐藏,进程驻留继续刷新);`WindowClosing` 钩子(RegisterHook)同样转隐藏并 `e.Cancel()`;真正的退出只有托盘菜单「退出」(或 `AppService.Quit()`)。必须保持 `Windows.DisableQuitOnLastWindowClosed: true` + `HiddenOnTaskbar`,否则隐藏/关窗会退出进程。托盘用 `app.SystemTray.New()` + `SetMenu`(显示窗口/刷新数据/退出),左键点击显示窗口。
- **拖拽**:Wails v3 的 JS 拖拽机制,元素 CSS 设 `--wails-draggable: drag`,按钮等禁拖区设 `no-drag`。**不要用** `-webkit-app-region`(WebView2 不支持)。见 `drag.js`:`mousedown` 后 `mousemove` 触发 `invoke("wails:drag")` → 后端 `PostMessage(WM_NCLBUTTONDOWN, HTCAPTION)`。
- **透明度(前端 CSS 实现)**:Wails v3 透明窗口走 DirectComposition(WS_EX_NOREDIRECTIONBITMAP),原生 SetLayeredWindowAttributes 会破坏渲染。透明度在前端 `document.body.style.opacity` 应用(仅主窗口,设置弹窗恒不透明)。不要再走原生 opacity 路径。
- **多账号**:`providers` 列表天然支持同 type 多实例,`id` 必须唯一(alertArmed 键 = providerID/windowKey)。设置面板 "+ 添加账号"(可先选厂商类型,仅列已注册类型)/"删除此账号" 按钮管理,`syncDraftFromDom()` 先回写 DOM 再重渲染。
- **新增厂商(插件式注册表)**:`internal/providers` 实现 `Provider` 接口(`Query(ctx) (*Result, error)`),在文件 `init()` 里 `Register(type, name, desc, factory, fields...)` 自注册。`fields`(ProviderField: key/label/kind text|password|checkbox)声明设置面板的动态参数表单,key 映射 `ProviderConfig` 槽位(workspace/cookie/detail.showUsageDetail)。`New()` 按 `Type` 查注册表;`Types()` 供前端枚举(设置面板每张卡片顶部选类型,表单按 schema 渲染)。**Go 的 `plugin` 包不支持 Windows**,运行时动态 .so 插件不可行,需要真·插件走外部进程模型(未实现)。
- **配置教程(help 字段)**:设置面板每张厂商卡片内置「获取配置信息教程」(ProviderField kind=help,Label 为多行步骤文案),教用户从浏览器 DevTools Network 复制 cookie、从控制台 URL 复制 workspace,手动填写。**不再有快捷登录**——CDP 拉起浏览器抓 cookie 的方案已废弃(依赖 Edge/Chrome + 配置复制,太重)。
- **cookie**:磁盘存 DPAPI 加密(非 Windows 平台 base64 `plain:` 前缀),内存明文;`config.json` 手改放明文也能加载(解密失败回退原文)。
- **前端与后端共享结构**:Go `config.AppConfig` / `providers.Result` 自动生成 TS 接口于 `frontend/bindings/`,别手写。
- **生成物勿手改**:`frontend/bindings/`、`frontend/dist/`(已 gitignore)。

## 已知坑(踩过)

1. **默认数据目录不可写时的应对**:`config.json` 与 WebView2 数据默认写 `os.UserConfigDir()`(Windows 为 `%AppData%\AIQuotaGlass`);该分区空间不足时应用启动会失败——用 `AQUOTA_CONFIG_DIR` 环境变量把运行数据目录迁移到其他分区。
2. **OpenCode 控制台已改版为 SPA(2026-11)**——`/console/...` 页面 HTML 里已无 SSR 数据(旧的 `rollingUsage:`/`usage.list`/`reWindows`/`reRecord` 全失效)。数据改由 Console JSON API 提供:`GET /console/api/go/status`(窗口用量,`access.meters.{fiveHour,week,month}`)、`GET /console/api/usage/summary?range=24h&includeLegacyKeys=true`(明细)、`GET /console/api/orgs`(workspace 留空时自动取)。请求头必须带 `Cookie: __Host-console_session=<token>` + `x-org-id: wrk_...`;数字字段常是字符串,用 `flexInt64` 兼容;成本单位 microCents(1e-8 USD)。实现见 `internal/providers/opencode-go.go`。
3. 验证 opencode 接口用 Go 的 net/http(仓库内 `-tags opencodee2e` 的 e2e 测试),**不要用** `curl.exe`/`Invoke-WebRequest`——本机沙箱里 schannel 报 `SEC_E_NO_CREDENTIALS` 全部 TLS 失败,且旧路径会 302 跳登录页。
4. Wails v3 alpha **没有内置通知 API**——通知走原生 `Shell_NotifyIconW` 气球(`internal/notify/notify_windows.go`),通过 `wails/v3/pkg/w32` 包直接 syscall,不启动 PowerShell 子进程,不写 .ps1 脚本文件。HWND 由 `notify.BindHWND(hwnd)` 在 `main.go` 窗口创建后注入。非 Windows 平台降级为 noop(`notify_other.go`)。
5. 透明窗口:`BackgroundTypeTransparent` 创建时生效;运行时透明度**必须走前端 CSS**(`document.body.style.opacity`)。原生 SetLayeredWindowAttributes(WS_EX_LAYERED)与 DirectComposition 冲突会破坏渲染——不要再走原生路径。
6. 贴边=缩条:每 800ms 轮询 `edge.SnapToEdge`(拖拽中左键按下时跳过,见 `snap_windows.go` 的 `mouseLeftDown`)+ 前端 `mouseup` 调 `SnapIfNearEdge()`。贴边后窗口自动缩成进度条(竖条 44x200 贴左右、横条 200x44 贴上下,见 `app.go` 的 `setSnapState`),显示 `snapProviderID`(设置面板「贴边展示账号」,空=自动跟随动态排序第一个非错误账号,后端传 ""、由前端 `updateSnapBar` 的 fallback 决定)的 5h/周/月 三条进度;点条 `ExpandWidget()` 恢复 340x300 并偏移 40px 离开吸附区。前端 `widget:snap` 事件({dir,providerID})切换形态。`SnapToEdge` 返回方向字符串,**窗口已贴边时也返回方向**(勿改回空串,否则缩条不触发)。拖拽用 `--wails-draggable: drag`。
7. WebView2 远程调试(仅调试):`Windows.AdditionalBrowserArgs: ["--remote-debugging-port=9223"]`,然后 CDP `Runtime.evaluate` 读 DOM。发布版必须移除。
8. `wails3 build` 默认 `CGO_ENABLED=0`,纯 Go,无需 gcc。`-tags production`。
9. 绑定接口参数警告:任何导出方法带接口/函数类型都会生成 `any` 并运行时报错——规避。
10. **天翼云(ctyun)网关签名**:eaichat 的所有 API 需要 `Web-Signature: SHA256("[按 key 排序的 k=v 参数]&sk&时间戳ms&随机8字符]")` + Cookie(YL-Token)。sk 由登录链产生:SHA256(密码)→IAM `/iam/login`(deviceCode=`iam:`+随机串,localStorage 持久)→CAS 302 拿 ST ticket→`eaiSysInfo`(AES-128-ECB,固定 key `chinatelecom@cnn` 解出 RSA 公钥 ssopk/ssopkid)→`ticketAuthorize`(clientKey=RSA-PKCS1v15(随机16字符) 的 hex;返回的 sessionKey 是**用 clientKey 原文再 AES-ECB 加密的**,必须解密才是真 sk)。会话(YL-Token cookie)7 天有效,按 provider 缓存,401 强制重登。e2e 测试:`go test ./internal/providers/ -tags ctyune2e -run TestCtyunE2E -v`(需 env CTYUN_ACCOUNT/CTYUN_PASSWORD)。
11. **商汤小浣熊(xiaohuanxiong)积分 API**:鉴权只需 `Authorization: Bearer <xhx_token cookie 的 JWT>`(无需 cookie,有效期约 30 天)。`GET /api/web/points/v1/balance` → available_points(每日+每月+奖励+加油包池);`GET /api/web/auth/v1/entitlement_info` → data.office 给方案/到期(data.code 是另一产品,勿用);`GET /api/web/points/v2/bills?paging.limit=50&type=expense` → 消耗流水(points 负值,created_at RFC3339+08:00,newest-first),翻页参数名是 `cursor`(paging.cursor/next_cursor 均被忽略),type 只接受 all/income/expense(consume/grant 报 400)。统一信封 {code,message,data},code!=0 即错误。进度按 10000 积分参考线(`balanceWindowRef`,100 单位货币参考线对积分太小——日发放就 500);`UsageDetail.TodayPoints` 仅展示,不参与活动判定(余额 Percent 已随消耗上升)。e2e:`go test ./internal/providers/ -tags xiaohuanxionge2e -run TestXiaohuanxiongE2E -v`(需 env XHX_TOKEN)。
12. **电信星辰智能体(teleagent)积分 API**:鉴权只需 `x-token: <cookie x-token 的 "Em9xR4:eyJ..." 租户前缀 JWT>` 请求头(userid 头与 cookie 均非必需,实测验证;有效期约 30 天,无 token 时 HTTP 401 + 信封 code 是字符串 "4001"——成功时 code 是数字 200,故信封解码要兼容两种类型)。`GET /meter/super-agent/user/portal/points/detail` → pointsBalance 总余额 + groups[].active[] 积分池(顶层 isAggregated 项的 totalQuota/usedQuota 已是 subItems 之和,**勿再遍历 subItems 求和否则翻倍**;isExpired 池与 invalid[] 不计入)。窗口 = 手工构造的 `balance` 窗口(Percent=已用/池总额 真实消耗率,`Used` 存**可用余额**以匹配"可用积分"标签,`Unit="积分"` 防 tooltip 落到 `$` 分支,`ResetInSec=-1`),池数据缺失时回退 `balanceWindowRef(..., 10000)`。**勿改回 `windowFromLimitRemaining`**——它把 `Used` 填成已用量且不设 `Unit`,前端 `quotaTitle`(frontend/src/main.ts)对 `key=="balance"` 直接用 `Used` 渲染,会显示成"可用积分: $548.66"(¥符号错+把已用当可用)。`GET /meter/super-agent/user/portal/usage/summary?startDate=&endDate=` → todayPointsUsed 今日消耗(TodayPoints 仅展示,统计约 30 分钟延迟)。e2e:`go test ./internal/providers/ -tags teleagente2e -run TestTeleagentE2E -v`(需 env TELEAGENT_TOKEN)。另:从浏览器往 CLI 传长 token 时**手工转写易错**(2026-12-02 实测 hash 不齐导致 401),可靠做法是页面内 `location.href='http://127.0.0.1:PORT/?t='+encodeURIComponent(cookie)` 导航到本地 HttpListener 落盘再读文件。
13. **teleagent 账号密码自动登录**(`teleagent_login.go`,双模式:workspace 有用户名即自动登录,cookie 槽存密码;空则手动 x-token)。master-auth 链:AJ-Captcha blockPuzzle(`POST /teleai-api/upms/public/captcha/get|check`,secretKey 来自 get 响应,y **恒为 5**,缺口定位=拼图 alpha>160 mask 内近白比例减环带差分)→ `getRsaPublicKey`(GET,POST 报 10980004)→ 密码 AES-128-GCM 封装(AAD=`loginName=..&keyId=..&timestamp=ms&requestId=uuid&clientId=..` 固定顺序;密文本体与后 16 字节 tag 分开 base64;`encryptedKeyIv`=RSA-OAEP-SHA256(服务端 SPKI, key|iv 28B);body 另带自生成 RSA-2048 SPKI 去 PEM 头的 `publicKey`)→ `accountNameLogin` → data.redirectUri 回跳种 operationToken cookie(`Em9xR4:` JWT 即 x-token)。**三个致命坑**:① `captchaCheckResult` 必须是**对象** `{"captchaVerification":"<AES-ECB(token---{\"x\":N,\"y\":5})>"}`——发裸字符串后端 JSON bind 失败→通用 10980005"系统繁忙"(HTTP 500);② UPMS code 10980005=服务端通用 500(auth/render 也返回它),不是限流;③ AES-ECB 要自实现(stdlib 无 ECB)。e2e:`go test ./internal/providers/ -tags teleagente2e -run TestTeleagentAutoLoginE2E -v`(需 env TELEAGENT_ACCOUNT/TELEAGENT_PASSWORD,实测 1.1s 全链通过)。token 缓存按 provider ID 存内存,401 强制重登(ctyun 先例);浏览器模拟拖动滑块需 MouseEvent 不带 buttons 字段。

## 目录规模
- 后端 ~700 行,前端 ~450 行。保持精简;新增功能优先复用 `internal/providers`/`internal/config` 抽象。
