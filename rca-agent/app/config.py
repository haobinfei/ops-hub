from pydantic_settings import BaseSettings, SettingsConfigDict


class Settings(BaseSettings):
    model_config = SettingsConfigDict(env_file=".env", env_file_encoding="utf-8", extra="ignore")

    app_host: str = "0.0.0.0"
    app_port: int = 8090
    log_level: str = "INFO"

    # 与 rcad 之间的共享密钥（Header: X-Agent-Token）
    agent_shared_secret: str = ""

    # 模型配置
    default_model: str = "deepseek/deepseek-chat"
    reviewer_model: str = "deepseek/deepseek-chat"
    litellm_api_base: str = ""
    litellm_api_key: str = ""
    llm_timeout_seconds: int = 60
    max_retries: int = 2

    # 观测数据源
    vm_query_url: str = ""
    loki_url: str = ""

    # ops-hub 回连与 MCP
    ops_hub_base_url: str = "http://core:8080"
    ops_hub_mcp_url: str = ""

    # LangGraph checkpoint 持久化（空 = 不启用：无断点续跑，仅本地/单测降级用）
    database_url: str = ""
    # checkpoint 表所在独立 schema（迁移 0065 创建；rca-agent 启动时在其内 setup）
    checkpoint_schema: str = "rca_agent"
    # TTL 清理任务的轮询间隔（秒）；实际 TTL 值每次从 rca_runtime_config 读
    checkpoint_cleanup_interval_seconds: int = 600

    # 编排预算
    max_review_rounds: int = 2
    enable_remediation: bool = True
    auto_heal_allowed: bool = False


settings = Settings()
