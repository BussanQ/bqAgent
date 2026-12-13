# GitHub Release 发布指南

在 GitHub 的 **Actions → Release → Run workflow** 选择要发布的分支。默认发布预览版，取消 `prerelease` 后发布正式版。当前[发布工作流](../.github/workflows/release.yml)由手动触发，使用内置 `GITHUB_TOKEN`，发布任务需要 `contents: write` 权限。

## 版本号

本地构建和 GitHub Release 使用 `vYYYYMMDD-短提交号`。例如，北京时间 2026 年 12 月 13 日构建提交 `e7038c0`，版本号为 `v20261213-e7038c0`。Git 短提交号至少 7 位，遇到前缀冲突时 Git 会自动延长。

工作流在打包前运行一次 `sh scripts/build-version.sh`。Git 标签、Release 标题、六个平台的压缩包和可执行文件共用这次生成的版本号，跨过午夜也保持一致。运行 `bqagent -v`、`bqagent -V` 或 `bqagent --version` 可查询版本，TUI 首行和 WebUI 的「设置 → 关于」也会显示它。

同一天发布同一个提交会得到相同的版本号。预览版和正式版共用同一标签。已有同名标签、草稿或已发布的 Release 时，工作流会停止并保留已有内容。要将同一版本的预览版转为正式版，可在 GitHub 上编辑该 Release，取消预览标记。缺少 Git 提交信息时不能发布。

## 发布内容

工作流先构建 WebUI，再用 Go 编译内嵌前端的可执行文件。Linux、macOS（文件名为 `darwin`）、Windows 各有 amd64 和 arm64 两种架构。Windows 使用 zip，其余使用 tar.gz，例如 `bqagent_v20261213-e7038c0_linux_amd64.tar.gz`。

每个压缩包包含可执行文件和中英文 README。工作流会先创建草稿，上传六个压缩包和 `SHA256SUMS`，最后公开发布。上传失败时草稿保留供检查。

## 本地验证

使用 Go、POSIX Shell、tar、zip、unzip 和 shasum 运行定向测试。测试在临时目录中用模拟编译器检查版本注入、目标平台、归档内容、校验和及错误处理。

```sh
go test ./internal/version -run '^(TestBuildVersionScript|TestVCSVersionUsesCommitInUTCPlusEight|TestReleaseArchives|TestReleaseFailures)$' -count=1
```

本地完整打包还需要 Git、Node.js 24 和 npm。请在仓库根目录执行以下命令。

```sh
make webui-build webui-verify
RELEASE_TAG="$(sh scripts/build-version.sh)" sh scripts/build-release.sh
```

输出目录为 `release/`。如果目录已存在，脚本会拒绝执行，避免混入旧附件。
