"""The same models describe the six advertised functions and validate their arguments."""
from __future__ import annotations

from typing import Any, Literal

from pydantic import BaseModel, ConfigDict, Field, StrictBool, field_validator


class Arguments(BaseModel):
    model_config = ConfigDict(str_strip_whitespace=True, allow_inf_nan=False)


class Search(Arguments):
    """检索飞书官方文档与精选 FAQ。常规问题用 DIRECT，多产品或复合问题用 DECOMPOSE，上位概念回溯用 STEP_BACK，口语故障或空命中重试用 HYDE。"""

    query: str = Field(min_length=1, description="结合历史补全后的独立检索问题。")
    strategy: Literal["DIRECT", "DECOMPOSE", "STEP_BACK", "HYDE"] = "DIRECT"
    scope: Literal["ALL", "DOC_ONLY", "FAQ_ONLY"] = "ALL"
    product: str = Field("", description="可选产品分类，不确定或涉及多个产品时留空。")
    sub_queries: list[str] = Field(default_factory=list, description="DECOMPOSE 的 2~3 条独立子查询。")
    step_back_query: str = Field("", description="STEP_BACK 的上位概念查询。")

    @field_validator("strategy", "scope", mode="before")
    @classmethod
    def normalize_selector(cls, value: object) -> object:
        return value.strip().upper() if isinstance(value, str) else value


class Inspect(Arguments):
    """摘要缺少细节时，定向核查会话中的单张原图或视频。"""

    attachment_id: str = Field(min_length=1, description="媒体索引中的真实 attachment_id。")
    focus_question: str = Field(min_length=1, description="需要核查的局部画面细节问题。")


class Create(Arguments):
    """申请发票工单或创建、更新 Bug 反馈工单。发票须用户明确确认后提交。"""

    scene_code: Literal[
        "bug.general", "invoice.reissue", "invoice.resend", "invoice.vat_special",
        "invoice.public_transfer", "invoice.harmony", "invoice.merge", "invoice.stuck",
    ]
    title_summary: str = Field("", description="工单简明标题摘要。")
    module_name: str = Field("", description="所属产品或功能模块。")
    payload: dict[str, Any] = Field(default_factory=dict, description="当前场景的结构化业务字段。")
    attachment_ids: list[str] = Field(default_factory=list, description="会话中关联附件的真实 ID。")
    confirmed: StrictBool = Field(False, description="客户是否已确认提交。Bug 默认确认，发票须明确确认。")


class Cancel(Arguments):
    """仅在客户明确要求撤回或取消已提交的 Bug 工单时调用。"""

    work_order_id: int = Field(0, ge=0, lt=2**63)
    ticket_no: str = ""
    reason: str = "user_cancelled"


class Query(Arguments):
    """只读查询当前客户的客服工单及最新处理进度。"""

    domain: str = Field("", description="可选域过滤，INVOICE 或 BUG。")
    scene_code: str = Field("", description="可选完整场景编码，查全部时省略。")
    status: str = ""
    work_order_id: int = Field(0, ge=0, lt=2**63)
    ticket_no: str = ""
    limit: int = 5


class Transfer(Arguments):
    """当用户要求转人工、需后台管理员介入或反复检索无果时，请求转人工。"""

    reason: str = Field(description="向客户展示的简短说明。")


TOOL_MODELS: dict[str, type[Arguments]] = {
    "search_knowledge": Search,
    "inspect_attachment": Inspect,
    "create_work_order": Create,
    "cancel_work_order": Cancel,
    "query_work_orders": Query,
    "transfer_to_human": Transfer,
}
WRITE_TOOLS = frozenset({"create_work_order", "cancel_work_order", "transfer_to_human", "suggest_human_handoff"})


def _schema(name: str, model: type[Arguments]) -> dict[str, Any]:
    schema = model.model_json_schema()
    parameters = {"type": "object", "properties": schema["properties"]}
    if "required" in schema:
        parameters["required"] = schema["required"]
    for prop in schema["properties"].values():
        prop.pop("title", None)
        prop.pop("default", None)
    return {"type": "function", "function": {
        "name": name, "description": schema["description"], "parameters": parameters,
    }}


FIXED_TOOL_SCHEMAS = [_schema(name, model) for name, model in TOOL_MODELS.items()]
RAG_ONLY_TOOL_SCHEMAS = [schema for schema in FIXED_TOOL_SCHEMAS if schema["function"]["name"] == "search_knowledge"]
