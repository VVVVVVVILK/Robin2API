package webui

import "embed"

// StaticFiles 将内嵌单页 Web 管理台静态资源直接编译进二进制文件。
//
//go:embed static/*
var StaticFiles embed.FS
