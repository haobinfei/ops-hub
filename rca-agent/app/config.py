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

    # 编排预算
    max_review_rounds: int = 2
    enable_remediation: bool = True
    auto_heal_allowed: bool = False


settings = Settings()
