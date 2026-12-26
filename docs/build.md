# 从源码构建与测试

[返回首页](../README.md)

`main` 提供与发布版对应的源码，GitHub Release assets 存放安装器、七种架构的 Linux 二进制和校验文件。Web 资源已内嵌，编译后端不需要 Node.js。

```bash
git clone https://github.com/k6nfmm7dbr-commits/sbx.git
cd sbx
CGO_ENABLED=0 go build -trimpath -o sbx-core ./cmd/sbx-core
./sbx-core version
```

使用 Go 1.27.5 或更高版本。后端和面板测试分别运行，面板测试还需 Node.js 22 和 npm。

```bash
go test ./...
npm ci --prefix tests --ignore-scripts --no-audit --no-fund
npm test --prefix tests
```
