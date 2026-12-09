-- 247_repair_platform_check_constraints.sql runs after upstream's 243 migration
-- on new databases and restores the fork provider allowlist without Ollama Cloud.
-- Reconcile both capabilities after all older migrations, for new and existing DBs.
ALTER TABLE channel_monitors
    DROP CONSTRAINT IF EXISTS channel_monitors_provider_check;
ALTER TABLE channel_monitors
    ADD CONSTRAINT channel_monitors_provider_check
    CHECK (provider IN ('openai', 'anthropic', 'gemini', 'antigravity', 'kiro',
                        'grok', 'fal', 'leonardo', 'atlascloud', 'apiz',
                        'higgsfield', 'kimi', 'zhipu', 'deepseek', 'minimax',
                        'bytedance', 'opencode_go', 'ollama_cloud'));

ALTER TABLE channel_monitor_request_templates
    DROP CONSTRAINT IF EXISTS channel_monitor_request_templates_provider_check;
ALTER TABLE channel_monitor_request_templates
    ADD CONSTRAINT channel_monitor_request_templates_provider_check
    CHECK (provider IN ('openai', 'anthropic', 'gemini', 'antigravity', 'kiro',
                        'grok', 'fal', 'leonardo', 'atlascloud', 'apiz',
                        'higgsfield', 'kimi', 'zhipu', 'deepseek', 'minimax',
                        'bytedance', 'opencode_go', 'ollama_cloud'));
