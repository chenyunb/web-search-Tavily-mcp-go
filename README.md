### web-search-Tavily-mcp-go
使用Go仿写的Tavily mcp服务。新增号池轮换，提示词优化。注：本项目大量使用AI并还处于测试阶段
### 运行
releases下载与本机相对应的文件
chmod +x给予权限
直接 ./tavily-mcp 不带任何参数，它会启动 stdio MCP server，然后等待 stdin 上的 JSON-RPC 请求
releases是静态编译的 Go 二进制
## 配置
示例
```json
{
  "mcpServers": {
    "tavily": {
      "type": "stdio",
      "command": "./tavily-mcp",
      "args": [],
      "env": {
        "TAVILY_API_KEY": "tvly-dev-XXX,tvly-XXX"
      }
    }
  }
}
```
支持多号轮换，使用,分隔
### 编译
目前先参考go.yaml
### 注意：本项目使用大量AI并处于测试阶段！！！！
## 下载文件即已知道相关风险
