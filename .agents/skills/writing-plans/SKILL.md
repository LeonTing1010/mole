---
name: writing-plans
description: 为 Mole 跨模块改动或性能实验制定可验收的计划。简单排查直接执行。
license: MIT
metadata: {author: LeonTing1010, version: '3.0.0'}
---

先比对相关的 `spec.md`、`tasks.md`、`docs/plans/` 与当前代码，识别已完成的旧任务。优化已安装版时，从安装回执和摘要确认实际基线。

按用户可观察的结果拆分，每项写明改动、验证方法、失败时如何恢复。区分离线验证、实网测量与启用。需留存时写入 `docs/plans/`，私有数据留在仓库外。
