# 第三方组件与数据来源

[MIT 许可证](../LICENSE)适用于 SBX 作者有权许可的代码和文档。以下项目保留各自的版权及许可条款。

- **[sing-box](https://github.com/SagerNet/sing-box)**：安装器单独下载并校验的运行程序。SBX 不包含 sing-box 源码。分发 sing-box 时请遵守[上游许可](https://github.com/SagerNet/sing-box/blob/v1.14.9/LICENSE)。
- **[ip2region](https://github.com/lionsoul2014/ip2region/tree/f8410adb250b075c20f4c6f463c4b52b821a7970)**：`internal/geo/province_data.go` 使用该版本的 `data/ipv4_source.txt` 生成，保留[上游许可及版权声明](third-party/ip2region-LICENSE.md)。生成过程见 [scripts/gen-province-cidr.py](../scripts/gen-province-cidr.py)，数据版本、完整性检查和适用范围见[访问控制](access-control.md)。
- **[blackmatrix7/ios_rule_script](https://github.com/blackmatrix7/ios_rule_script)**：服务目录参考上游的规则名称，实际规则按需要下载。规则内容遵循上游条款，未随本仓库附带下载缓存。
- **Go 和 Web 测试依赖**：SQLite 及相关依赖版本见 [go.mod](../go.mod) 和 [go.sum](../go.sum)；前端测试使用的 jsdom 等依赖见 [tests/package-lock.json](../tests/package-lock.json)。SBX 的许可不取代依赖自身的许可。
