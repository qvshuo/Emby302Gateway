# Emby302Gateway

将 Emby STRM 播放请求重定向到 OpenList 返回的 CDN 直链地址。

## 原理

```mermaid
flowchart LR
    C["Emby 客户端"] -->|播放请求| G{"OpenList<br/>STRM?"}
    G -->|是| R["请求 OpenList<br/>返回 302"]
    R --> D["客户端直连 CDN"]
    G -->|否| P["转发 Emby<br/>透传响应"]
    P --> N["客户端正常播放"]
```

## 前提

STRM 指向 OpenList 的 `/d/...` 文件地址。

可用示例：

```text
https://openlist.example.com/d/Movies/example.mp4
http://localhost:5244/d/example.mp4
```

无效示例：

```text
https://openlist.example.com/p/Movies/example.mp4
https://openlist.example.com/s/example.mp4
https://cdn.example.com/file/example.mp4
115://xxx
alist://xxx
```

## 部署

1. 克隆仓库并准备配置文件：

```bash
git clone https://github.com/qvshuo/Emby302Gateway.git --depth=1 && cd Emby302Gateway
cp .env.example .env
```

2. 编辑 `.env`，填写 Emby 和 OpenList 地址及密钥：

| 环境变量 | 说明 | 默认值 |
| --- | --- | --- |
| `EMBY_HOST` | Emby HTTP(S) 地址 | 必填 |
| `EMBY_API_KEY` | Emby API 密钥（设置 → API 密钥） | 必填 |
| `OPENLIST_ADDR` | OpenList HTTP(S) 地址，协议、主机、端口及路径前缀需与 STRM 一致 | 必填 |
| `OPENLIST_TOKEN` | OpenList 令牌（管理 → 设置 → 其他 → 令牌） | 必填 |
| `PORT` | 网关监听端口，1–65535 | `18096` |

3. 启动服务：

```bash
docker compose up -d --build
```

## 连接

将 Emby 客户端的服务器地址配置为网关地址：`http://你的服务器IP:18096`。

播放符合条件的 STRM 视频时，网关通过 302 重定向让客户端直连 OpenList 解析出的 CDN 直链，省去 Emby 所在设备传输视频的上下行流量。本地视频、音频、转码请求及无法解析为直链的资源均转发给 Emby。

## 教程

- [OpenList + STRM + Emby + 302 重定向网关的家庭影院部署方案](https://anjing.art/posts/2026-01-16-OpenList%20%2B%20STRM%20%2B%20Emby%20%2B%20302%20%E9%87%8D%E5%AE%9A%E5%90%91%E7%BD%91%E5%85%B3%E7%9A%84%E5%AE%B6%E5%BA%AD%E5%BD%B1%E9%99%A2%E9%83%A8%E7%BD%B2%E6%96%B9%E6%A1%88)

## License

[MIT](LICENSE)
