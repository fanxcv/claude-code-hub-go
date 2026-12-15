package pctx

// SetStableSession 装入本次请求的稳定会话标识。
//
// 只由会话守卫步骤在拿到可信会话（客户端携带或按租户/密钥恢复）时写入；
// 网关现场生成的逐请求会话不得写入，否则跨请求没有稳定隔离依据。
func (c *Context) SetStableSession(id string) {
	if c == nil || id == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stableSession = id
}

// StableSession 取本次请求的稳定会话标识。
//
// 第二个返回值为 false 表示没有可信稳定会话（未走会话守卫、会话身份为逐请求生成等）。
func (c *Context) StableSession() (string, bool) {
	if c == nil {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stableSession == "" {
		return "", false
	}
	return c.stableSession, true
}
