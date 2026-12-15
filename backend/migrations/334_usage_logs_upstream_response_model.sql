-- 仅保存已开启展示渠道的上游响应模型。旧程序可继续写入，不用请求或映射模型回填历史数据。
ALTER TABLE usage_logs
    ADD COLUMN IF NOT EXISTS upstream_response_model VARCHAR(200);
