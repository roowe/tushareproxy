# tushareproxy

为 `tushare.pro` 提供本地代理和缓存。

## 开发动机

我之前会时不时回测一些模型，所以最早的缓存设计是围绕特定 `end_date` 参数展开的。现在我每天都会使用 `tushare.pro` 的数据做复盘，原来的缓存机制就不够顺手了。

现在这版重新设计了缓存机制，允许调用方按不同 API 设计刷新时间，也可以通过 `namespace` 做项目隔离。一个可直接参考的客户端实现见 [example/tushare_api.py](example/tushare_api.py)。

## 核心能力

- 代理 `tushare.pro` 的 `/dataapi`，默认通过 HTTPS 请求 `https://api.tushare.pro`（可在配置中自定义上游地址与超时）
- 基于 `bbolt` + `gzip` 做本地持久化缓存，仅落盘响应数据，不落盘请求体与明文 `token`
- 缓存键为 `namespace + 规范化请求体`
- 支持请求级 `_cache`：`namespace`、`ttl`、`expires_at`、`no_cache`
- 并发相同缓存未命中请求自动合并回源（`singleflight`），减少对 Tushare 频控的消耗
- 响应附带 `X-Cache` 头（`HIT` / `MISS` / `BYPASS` / `DISABLED`），方便排查命中情况
- 只有当 tushare 返回 `code=0` 且有数据时才写缓存

## 快速开始

安装：

```bash
go install github.com/roowe/tushareproxy@latest
```

运行：

```bash
mkdir tushareproxy && cd tushareproxy
cp proxy.json.example proxy.json
~/go/bin/tushareproxy
```

也可显式指定配置文件或查看版本：

```bash
tushareproxy ./proxy.json
tushareproxy -version
```

> 提示：`proxy.json.example` 默认监听 `0.0.0.0:1155`。若部署在公网服务器且仅限本机访问，建议改为 `127.0.0.1` 或通过防火墙限制端口访问。

## Docker 部署

直接暴露端口（默认 `1155`），无需配置 Nginx 代理：

```bash
docker compose up -d --build
```

查看状态、日志与停止（`-d` 已在后台运行，`logs -f` 按 `Ctrl+C` 仅退出日志查看，不影响服务）：

```bash
docker compose ps
docker compose logs -f --tail=100
docker compose down
```

开机自启动：[docker-compose.yml](docker-compose.yml) 已配置 `restart: unless-stopped`，在 Linux 宿主机确保 Docker 服务开机自启即可：

```bash
systemctl enable docker
```

自定义宿主机映射端口（例如改为 `8080`）：

```bash
PORT=8080 docker compose up -d
```

默认使用镜像内置配置（日志输出到 `stdout`，数据持久化在宿主机 `./data`）。如需自定义配置，先执行 `cp proxy.json.example proxy.json` 修改后，再取消 [docker-compose.yml](docker-compose.yml) 中 `./proxy.json:/app/proxy.json:ro` 的注释并重启。

一键构建并推送镜像到远端主机部署：

```bash
START=1 ./scripts/deploy.sh user@host        # 默认 linux/amd64
START=1 ./scripts/deploy.sh user@host arm64  # linux/arm64
```

## Python 客户端

推荐直接使用 [example/tushare_api.py](example/tushare_api.py) 替换原有的 tushare pro 接口。

初始化：

```python
ts_token = "your_tushare_token_here"
pro = DataApi(ts_token)
```

如果要显式指定代理地址：

```python
pro = DataApi(ts_token, http_url="http://127.0.0.1:1155/dataapi")
```

或者：

```bash
export TUSHARE_DATAAPI_URL=http://127.0.0.1:1155/dataapi
```

调用示例：

```python
df = pro.stock_basic(
    exchange="",
    list_status="L",
    fields="ts_code,symbol,name,area,industry,list_date",
)
print(df.head())

df = pro.trade_cal(
    exchange="",
    start_date="20230101",
    end_date="20231231",
)
print(df.head())
```

### 示例客户端的缓存行为

[example/tushare_api.py](example/tushare_api.py) 会自动给每次请求附带 `_cache`，你不需要在 `pro.xxx(...)` 里手动传。

默认策略：

- `namespace` 按 `PROJECT_CACHE_NAMESPACE:api_name` 生成
- `expires_at` 自动算到下一个刷新时间点
- `ttl` 自动算成 `expires_at - now`
- `no_cache = False`

如果你要调整刷新策略，直接改 [example/tushare_api.py](example/tushare_api.py) 里的常量：

```python
PROJECT_CACHE_NAMESPACE = "myproject"
DEFAULT_REFRESH_HOUR = 20
SPECIAL_REFRESH_HOURS = {
    "margin_detail": 9,
}
```

## `_cache` 协议

如果你不是用 [example/tushare_api.py](example/tushare_api.py)，而是直接调 `tushareproxy` 的 HTTP 接口，可以手动传顶层 `_cache`：

```python
payload = {
    "api_name": "daily",
    "token": "your_tushare_token_here",
    "params": {
        "ts_code": "000001.SZ",
        "start_date": "20240101",
        "end_date": "20240131",
    },
    "fields": "ts_code,trade_date,open,high,low,close,vol",
    "_cache": {
        "namespace": "myproject:daily",
        "ttl": 300,
        "expires_at": 1773200400,
        "no_cache": False,
    },
}
```

字段说明：

- `namespace`: 缓存命名空间
- `ttl`: 相对过期时间，单位秒
- `expires_at`: 绝对过期时间，Unix timestamp，单位秒
- `no_cache`: 直接回源，不读缓存，也不写缓存

优先级：

1. `no_cache=true` 时，直接回源，不读也不写缓存
2. 同时传 `ttl` 和 `expires_at` 时，取更早过期的那个
3. 都不传时，使用服务端默认 TTL

## 注意事项

- 对于不传 `end_date` 或包含当前交易日的数据，建议按 API 设计刷新时间
- 使用示例客户端时，优先改 [example/tushare_api.py](example/tushare_api.py) 的刷新常量
- 手写 HTTP 请求时，再显式设置 `_cache.ttl` 或 `_cache.expires_at`

## 许可证

MITNC-1.0（`LicenseRef-MITNC-1.0`），见 [LICENSE](LICENSE)。
