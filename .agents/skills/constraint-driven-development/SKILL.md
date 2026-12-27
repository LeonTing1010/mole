---
name: constraint-driven-development
description: 修改 Mole 的调档、选路、配置或部署逻辑时，先用回归测试固定行为。
license: MIT
metadata: {author: LeonTing1010, version: '3.0.0'}
---

1. 在对应包写 Go 测试或在 `scripts/*_test.py` 写 unittest。用临时 HOME、回环服务和模拟时钟复现，确认测试因目标行为失败。
2. 最小改动后复跑。用 `Why` 说明真实故障和要保护的行为，避免只匹配源码文本。
3. 按改动补边界。调档检查手动覆盖、链路切换与过期结果，路由检查直连、拦截和故障回退，部署检查失败回滚。按 `verify` 验收。
