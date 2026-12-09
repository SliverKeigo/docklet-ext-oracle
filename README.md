# docklet-ext-oracle

Docklet 的 Oracle 驱动，用 [go-ora](https://github.com/sijms/go-ora) 实现，不依赖 Oracle Instant Client。支持 Oracle 10.2 到 23ai，macOS（arm64 / x64）和 Windows（x64 / arm64）。

Docklet 会从本仓库的 Releases 自动下载安装和更新，通常不用手动装。

驱动作为独立进程运行，按 [docklet-driver-api](https://github.com/SliverKeigo/docklet-driver-api) 定义的协议通过 stdin/stdout 收发 JSON 行。

## 开发

```sh
go test ./...
./scripts/package.sh                # 打包到 dist/oracle，可在 Docklet 设置里「从目录安装」
./scripts/package.sh darwin amd64   # 交叉编译
```

连真实库的只读测试，不设置 HOST 时跳过：

```sh
export DOCKLET_ORACLE_TEST_HOST=db.example.com DOCKLET_ORACLE_TEST_PORT=1521
export DOCKLET_ORACLE_TEST_SID=orcl     # 或 DOCKLET_ORACLE_TEST_SERVICE=...
export DOCKLET_ORACLE_TEST_USER=scott
read -rs DOCKLET_ORACLE_TEST_PASSWORD && export DOCKLET_ORACLE_TEST_PASSWORD
go test -count=1 -run RealDatabase -v
```

## 发布

改 `manifest.json` 的 `version` 和 `main.go` 的 `DriverVersion`，推送后打 tag `v<version>`。CI 会编译两个平台，连同 `driver.json` 一起发到 Releases，Docklet 下次启动时更新。

## License

MIT
