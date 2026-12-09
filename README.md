# docklet-ext-oracle

Docklet 的 Oracle 驱动。基于 [go-ora](https://github.com/sijms/go-ora)（纯 Go 实现的 Oracle 网络协议）：

- **不需要 Oracle Instant Client**，单个可执行文件，下载即用，没有任何设置项
- 同一个驱动支持 **Oracle Database 10.2 至 23ai**，连接多个不同版本的库也没有客户端版本冲突
- macOS arm64 / x64

已在 Oracle Database 19c Standard Edition 2 上做过只读实测。

## 安装与更新

一般不需要手动安装：

- **自动安装**：新建连接时，如果本机还没有 Oracle 驱动，「测试连接」或打开连接会先从本仓库的 GitHub Releases 下载安装，不弹确认。
- **自动更新**：Docklet 启动时会检查最新 Release，有更高版本就下载安装。如果当时有通过该驱动打开的连接，就跳过，下次启动再更新。
- **手动**：设置 → 驱动 →「检查更新」可以随时重新检查；也可以「从目录安装」本地打包的 `dist/oracle`。

Docklet 下载后会先核对包的大小和 sha256，再解压到 `~/Library/Application Support/Docklet/drivers/oracle/`。sha256 写在同一个 Release 的 `driver.json` 里。

## 工作方式

驱动是一个独立进程，Docklet 按需启动它，通过 stdin/stdout 通信：每行一个 JSON 请求，每行一个 JSON 响应。协议由 [docklet-driver-api](https://github.com/SliverKeigo/docklet-driver-api) 的 `protocol.rs` 定义，`protocol.go` 照着实现，字段名和错误格式两边一致。每个请求单独开一个 goroutine 处理，所以取消请求能送到正在执行的查询。

| 文件 | 内容 |
|---|---|
| `main.go` | 入口；`DriverVersion` 必须和 `manifest.json` 里的版本一致（有测试检查） |
| `protocol.go` | 协议：请求和响应、数据结构、错误码 |
| `driver.go` | 连接、元数据浏览、执行查询、取消查询 |
| `metadata.go` | 索引、约束、双向外键、触发器、注释、统计信息；DDL 通过 `DBMS_METADATA` 获取 |
| `convert.go` | 类型名称、单元格的值、错误的转换 |
| `statement.go` | 判断语句是否会写库（未经确认的写操作一律拒绝）、去掉末尾分号 |
| `manifest.json` | Docklet 识别驱动用的清单：id、版本、接口版本、可执行文件名 |

### 行为约定

- **元数据只查 `ALL_*` 视图**，当前用户看不到的对象不会出现。唯一的例外是表占用空间：先查 `DBA_SEGMENTS`，没有权限时退回 `USER_SEGMENTS`。
- **11g 及更早版本**的 `ALL_USERS` 没有 `ORACLE_MAINTAINED` 列，这时改用内置的系统用户名单来过滤系统模式。
- **自动提交**：用户确认过的语句执行后立即生效。
- **末尾分号**：Oracle 不接受 SQL 语句末尾的 `;`（会报 ORA-00911），所以执行前会去掉；`BEGIN`/`DECLARE` 开头的 PL/SQL 块保留分号。
- **数值**：没有小数位、精度 1 到 18 的 `NUMBER` 列转成整数；其他数值（包括 `NUMBER(20)` 这种可能超出 64 位整数范围的）按原样作为文本返回，不丢精度。
- **日期时间**：`DATE` 格式为 `YYYY-MM-DD HH:MM:SS`；带时区的时间戳会加上时区偏移。
- **国家字符集类型**：go-ora 区分不了 `VARCHAR2` 和 `NVARCHAR2`（`CHAR`/`NCHAR`、`CLOB`/`NCLOB` 也一样）。所以结果里有这几类列时，会再用 `DBMS_SQL.DESCRIBE_COLUMNS2` 解析一次查询来补全类型名。这一步只解析不执行，失败时保留原来的类型名。
- **取消查询**：取消的是 Go 的 context，连接取消后仍然可用。

## 开发

需要 Go（版本见 `go.mod`）。

```sh
go vet ./...
go test ./...            # 单元测试和协议测试，不连数据库
./scripts/package.sh     # 打包本机平台到 dist/oracle
./scripts/package.sh darwin amd64   # 交叉编译其他平台
```

### 连真实数据库的只读测试

这个测试只做读取，不建表也不改数据。它会依次测：连接、列出模式/表/视图、读取列信息、分页查询和 COUNT、读取表结构信息和 DDL、数据类型转换、未确认的写操作被拦截、取消耗时查询。不设置 `DOCKLET_ORACLE_TEST_HOST` 时自动跳过。

```sh
export DOCKLET_ORACLE_TEST_HOST=db.example.com
export DOCKLET_ORACLE_TEST_PORT=1521
export DOCKLET_ORACLE_TEST_SID=orcl            # 或者 DOCKLET_ORACLE_TEST_SERVICE=FREEPDB1
export DOCKLET_ORACLE_TEST_USER=scott
export DOCKLET_ORACLE_TEST_TABLE=EMP           # 可选，默认取第一张表
read -rs DOCKLET_ORACLE_TEST_PASSWORD && export DOCKLET_ORACLE_TEST_PASSWORD
go test -count=1 -run RealDatabase -v
```

密码请只放在环境变量里，不要写进文件，也不要留在 shell 历史中（上面用 `read -s` 输入）。

## 发布

1. 同时改 `manifest.json` 的 `version` 和 `main.go` 的 `DriverVersion`，提交并推送。
2. 推送 tag `v<version>`，例如 `git tag v0.1.3 && git push origin v0.1.3`。

`.github/workflows/release.yml` 会依次：

- 跑 vet 和测试
- 交叉编译 darwin-arm64 和 darwin-x64，打成 `docklet-driver-oracle-<version>-<platform>.tar.gz`
- 用 `scripts/driver_entry.py` 生成 `driver.json`，里面有版本号和每个包的下载地址、sha256、大小；tag 和 `manifest.json` 的版本对不上时会直接失败
- 创建 Release，上传上面的包和 `driver.json`

Docklet 读取 `releases/latest/download/driver.json` 来发现新版本，所以 Release 一发布，用户下次启动 Docklet 或点「检查更新」就能装上。Docklet 本体打包前还要跑一次它仓库里的 `scripts/update_registry.py`，更新内置注册表。这份注册表在读不到 GitHub 时作为后备。
