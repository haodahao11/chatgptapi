package admin

// appVersion 是构建时注入的版本号。默认值用于本地直接 go run 或未注入版本的开发构建。
// 正式镜像由 Dockerfile 通过 -ldflags 使用 VERSION 或发布标签覆盖该值。
var appVersion = "3.3.59"
