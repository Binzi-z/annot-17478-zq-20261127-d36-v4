# 虚拟存储快照的残留字节核对

题面见 task/PROMPT.txt。仓库附本地合成输入及其格式检查（根目录 `fixture.json`
与 `fixture_test.go` 为原始脚手架，保持不变）。

实际的只读退役复核工具位于：

- `residual/` —— 纯标准库、零文件系统依赖的复核引擎、两份核心合成映射
  （A：索引落盘但指针未切换；B：短分片发布后旧读者仍固定映射）、稀疏大图、
  朴素逐字节参考表与报告渲染，详见 `residual/README.md`。
- `cmd/residual-audit/` —— CLI 入口，默认输出到 stdout，不触碰任何真实盘符。

快速运行：

```powershell
go test ./...
go run ./cmd/residual-audit -map all
```
