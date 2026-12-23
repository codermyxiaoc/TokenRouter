-- 分组增加可空 8K 生图单价，保留旧价目及未配置状态。
ALTER TABLE groups ADD COLUMN IF NOT EXISTS image_price_8k DECIMAL(20,8);

COMMENT ON COLUMN groups.image_price_8k IS '8K 分辨率图片生成单价 (USD)';
