# docklet-ext-oracle

[Docklet](https://github.com/SliverKeigo/docklet-app) 的 Oracle 数据库驱动，基于纯 Go [go-ora](https://github.com/sijms/go-ora) 实现，**无需安装 Oracle Instant Client**。支持 Oracle Database 10.2 至 23ai，预编译发布覆盖 macOS（`arm64` / `x64`）与 Windows（`x64` / `arm64`）。

## 安装

在 Docklet 的 **设置 → 驱动** 中手动下载安装或升级到指定版本（永不静默自动更新），也可以在本地构建后选择 **从目录安装…**。

## 功能特性

驱动作为独立进程运行，按 [docklet-driver-api](https://github.com/SliverKeigo/docklet-driver-api) 协议通过 stdin / stdout 收发 JSON 行，支持：

- **连接与加密**：Service Name 与 SID 连接方式，支持 TLS / SSL 加密（`sslMode`: `disable` / `prefer` / `require`）。
- **元数据与导出**：模式、表、视图、列（含精度/标度与国家字符集）、索引、约束、外键、触发器、表统计信息及 `DBMS_METADATA` DDL 读取与批量导出。
- **查询与事务**：手动提交 / 自动提交事务管理（`commit` / `rollback`）、查询取消（`cancelQuery`）、大结果集预取（`PREFETCH_ROWS=1000`）与字符集表单缓存优化。
- **安全护栏**：写操作与 PL/SQL 块强制确认拦截、敏感凭据日志脱敏、非有限浮点安全编码，并由属性测试持续验证。

## 本地开发与测试

```sh
go test ./...
./scripts/package.sh                # 打包到 dist/oracle，可在 Docklet 设置里「从目录安装」
./scripts/package.sh darwin amd64   # 交叉编译
```

连接真实数据库的只读测试（未设置 `DOCKLET_ORACLE_TEST_HOST` 时自动跳过）：

```sh
export DOCKLET_ORACLE_TEST_HOST=db.example.com DOCKLET_ORACLE_TEST_PORT=1521
export DOCKLET_ORACLE_TEST_SID=orcl     # 或 DOCKLET_ORACLE_TEST_SERVICE=...
export DOCKLET_ORACLE_TEST_USER=scott
read -rs DOCKLET_ORACLE_TEST_PASSWORD && export DOCKLET_ORACLE_TEST_PASSWORD
go test -count=1 -run RealDatabase -v
```

## 发布

同步更新 `manifest.json` 的 `version` 与 `main.go` 的 `DriverVersion`，推送后打 tag `v<version>`。GitHub Actions 会交叉编译各平台产物并连同 `driver.json` 发布到 Releases。

## License

[MIT](./LICENSE)
