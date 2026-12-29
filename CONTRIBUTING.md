# 参与贡献 / Contributing

欢迎提交问题报告、测试结果和功能建议。安全问题请参阅 [SECURITY.md](SECURITY.md)。只使用虚构的邮件和测试凭证，切勿上传真实配置、客户数据或私钥。

## 代码与文档贡献

本项目采用 [AGPL-3.0-only](LICENSE) 并提供[独立商业授权](COMMERCIAL.md)。贡献者保留自己的版权。仅按 AGPL 提交的补丁并不自动赋予维护者以商业条款再授权的权利。

提交代码或文档前，请先开 Issue 讨论。为确保两种授权方式都能继续使用，维护者仅在核实贡献来源、确认贡献者有权提交，并另行取得包含商业再授权权利的书面贡献许可后才会合并外部贡献。若尚未完成这些步骤，PR 将暂缓合并。提交 Issue、PR 或签署提交记录本身不构成额外授权。请勿提交未获授权的雇主代码或第三方材料。

## Development checks

```sh
go test -race ./...
go vet ./...
mkdir -p bin
CGO_ENABLED=0 go build -o bin/postmaster-v2 ./cmd/postmaster
python3 tests/smoke.py
```

Please discuss changes before submitting a patch. Contributors retain copyright. External code and documentation will not be merged until provenance is verified and a separate written contribution agreement permitting commercial sublicensing is in place. A pull request alone grants no additional commercial rights. Use synthetic test data only.
