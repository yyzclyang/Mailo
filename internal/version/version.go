package version

// 统一保存应用默认版本，打包时由链接器 -X 注入实际版本；CI 推标签时会直接解析此行声明。
var Current = "0.2.2"
