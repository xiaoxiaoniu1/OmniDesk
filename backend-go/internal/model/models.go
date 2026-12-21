package model

import "time"

// 可空唯一键使用指针，缺省值写入 SQL NULL。
type AdminUser struct {
	ID            int64      `gorm:"column:id;primaryKey;autoIncrement"`
	UserID        string     `gorm:"column:user_id;size:32;uniqueIndex"`
	Email         string     `gorm:"column:email;size:128;uniqueIndex"`
	Nickname      string     `gorm:"column:nickname;size:64"`
	Avatar        string     `gorm:"column:avatar;size:512"`
	Access        string     `gorm:"column:access;size:32"`
	Status        int8       `gorm:"column:status"`
	LastLoginTime *time.Time `gorm:"column:last_login_time"`
	CreateTime    time.Time  `gorm:"column:create_time;autoCreateTime"`
	UpdateTime    time.Time  `gorm:"column:update_time;autoUpdateTime"`
}

func (AdminUser) TableName() string { return "admin_user" }

type CustomerUser struct {
	ID            int64      `gorm:"column:id;primaryKey;autoIncrement"`
	UserID        string     `gorm:"column:user_id;size:32;uniqueIndex"`
	Username      string     `gorm:"column:username;size:64;uniqueIndex"`
	PasswordHash  string     `gorm:"column:password_hash;size:255"`
	Nickname      string     `gorm:"column:nickname;size:64"`
	Status        int8       `gorm:"column:status"`
	LastLoginTime *time.Time `gorm:"column:last_login_time"`
	CreateTime    time.Time  `gorm:"column:create_time;autoCreateTime"`
	UpdateTime    time.Time  `gorm:"column:update_time;autoUpdateTime"`
}

func (CustomerUser) TableName() string { return "customer_user" }

type IMConversation struct {
	ID             int64     `gorm:"column:id;primaryKey;autoIncrement"`
	ConversationID string    `gorm:"column:conversation_id;size:32;uniqueIndex"`
	CustomerID     string    `gorm:"column:customer_id;size:32;uniqueIndex"`
	NextSeq        int64     `gorm:"column:next_seq"`
	CreatedAt      time.Time `gorm:"column:created_at"`
	UpdatedAt      time.Time `gorm:"column:updated_at"`
}

func (IMConversation) TableName() string { return "im_conversation" }

type IMSession struct {
	ID                  int64      `gorm:"column:id;primaryKey;autoIncrement"`
	SessionID           string     `gorm:"column:session_id;size:32;uniqueIndex"`
	ConversationID      string     `gorm:"column:conversation_id;size:32;index"`
	CustomerID          string     `gorm:"column:customer_id;size:32;index"`
	SessionKind         string     `gorm:"column:session_kind;size:16"` // AGENT, HUMAN
	Mode                string     `gorm:"column:mode;size:32"`         // AI_AGENT, QUEUEING, HUMAN_AGENT, CLOSED
	AssignedStaffID     *string    `gorm:"column:assigned_staff_id;size:32"`
	CurrentGenerationID *string    `gorm:"column:current_generation_id;size:32"`
	Status              string     `gorm:"column:status;size:16"` // OPEN, ENDED
	StartedAt           time.Time  `gorm:"column:started_at"`
	ExpiresAt           time.Time  `gorm:"column:expires_at"`
	EndedAt             *time.Time `gorm:"column:ended_at"`
	CreatedAt           time.Time  `gorm:"column:created_at"`
	UpdatedAt           time.Time  `gorm:"column:updated_at"`
}

func (IMSession) TableName() string { return "im_session" }

type IMConversationMember struct {
	ID             int64     `gorm:"column:id;primaryKey;autoIncrement"`
	MemberID       string    `gorm:"column:member_id;size:32;uniqueIndex"`
	ConversationID string    `gorm:"column:conversation_id;size:32"`
	ActorType      string    `gorm:"column:actor_type;size:16"` // CUSTOMER, STAFF
	ActorID        string    `gorm:"column:actor_id;size:32"`
	LastReadSeq    int64     `gorm:"column:last_read_seq"`
	JoinedAt       time.Time `gorm:"column:joined_at"`
	CreatedAt      time.Time `gorm:"column:created_at"`
	UpdatedAt      time.Time `gorm:"column:updated_at"`
}

func (IMConversationMember) TableName() string { return "im_conversation_member" }

type IMMessage struct {
	ID                 int64     `gorm:"column:id;primaryKey;autoIncrement"`
	MessageID          string    `gorm:"column:message_id;size:32;uniqueIndex"`
	ConversationID     string    `gorm:"column:conversation_id;size:32;index"`
	SessionID          string    `gorm:"column:session_id;size:32;index"`
	Seq                int64     `gorm:"column:seq"`
	SenderType         string    `gorm:"column:sender_type;size:16"` // CUSTOMER, STAFF, AI, SYSTEM
	SenderID           string    `gorm:"column:sender_id;size:32"`
	ClientMsgID        *string   `gorm:"column:client_msg_id;size:64"`
	SourceGenerationID *string   `gorm:"column:source_generation_id;size:32"`
	MessageType        string    `gorm:"column:message_type;size:16"` // TEXT, IMAGE, VIDEO, MEDIA, SYSTEM
	URL                *string   `gorm:"column:url"`
	ContentJSON        string    `gorm:"column:content_json;type:longtext"`
	ReplyToMessageID   *string   `gorm:"column:reply_to_message_id;size:32"`
	CreatedAt          time.Time `gorm:"column:created_at"`
}

func (IMMessage) TableName() string { return "im_message" }

type IMStaffNote struct {
	ID             int64     `gorm:"column:id;primaryKey;autoIncrement"`
	NoteID         string    `gorm:"column:note_id;size:32;uniqueIndex"`
	ConversationID string    `gorm:"column:conversation_id;size:32;index"`
	SessionID      string    `gorm:"column:session_id;size:32"`
	StaffID        string    `gorm:"column:staff_id;size:32"`
	Content        string    `gorm:"column:content;size:4000"`
	CreatedAt      time.Time `gorm:"column:created_at"`
}

func (IMStaffNote) TableName() string { return "im_staff_note" }

type IMDialogConfig struct {
	ID                   int64     `gorm:"column:id;primaryKey;autoIncrement"`
	ConfigKey            string    `gorm:"column:config_key;size:32;uniqueIndex"`
	AgentSessionTTLHours *int      `gorm:"column:agent_session_ttl_hours"`
	HumanSessionTTLHours *int      `gorm:"column:human_session_ttl_hours"`
	UpdatedBy            *string   `gorm:"column:updated_by;size:32"`
	CreatedAt            time.Time `gorm:"column:created_at"`
	UpdatedAt            time.Time `gorm:"column:updated_at"`
}

func (IMDialogConfig) TableName() string { return "im_dialog_config" }

type IMWelcomeConfig struct {
	ID             int64     `gorm:"column:id;primaryKey;autoIncrement"`
	ConfigKey      string    `gorm:"column:config_key;size:32;uniqueIndex"`
	WelcomeMessage *string   `gorm:"column:welcome_message"`
	UpdatedBy      *string   `gorm:"column:updated_by;size:32"`
	CreatedAt      time.Time `gorm:"column:created_at"`
	UpdatedAt      time.Time `gorm:"column:updated_at"`
}

func (IMWelcomeConfig) TableName() string { return "im_welcome_config" }

type IMOutbox struct {
	ID          int64      `gorm:"column:id;primaryKey;autoIncrement"`
	EventID     string     `gorm:"column:event_id;size:32;uniqueIndex"`
	AggregateID string     `gorm:"column:aggregate_id;size:32"`
	EventType   string     `gorm:"column:event_type;size:64"`
	PayloadJSON string     `gorm:"column:payload_json;type:longtext"`
	Status      string     `gorm:"column:status;size:16"` // PENDING, PROCESSING, DONE, DEAD
	Attempts    int        `gorm:"column:attempts"`
	NextRetryAt time.Time  `gorm:"column:next_retry_at"`
	LeaseUntil  *time.Time `gorm:"column:lease_until"`
	CreatedAt   time.Time  `gorm:"column:created_at"`
	UpdatedAt   time.Time  `gorm:"column:updated_at"`
}

func (IMOutbox) TableName() string { return "im_outbox" }

type IMAssignTask struct {
	ID             int64      `gorm:"column:id;primaryKey;autoIncrement"`
	TaskID         string     `gorm:"column:task_id;size:32;uniqueIndex"`
	ConversationID string     `gorm:"column:conversation_id;size:32"`
	SessionID      string     `gorm:"column:session_id;size:32;uniqueIndex"`
	Status         string     `gorm:"column:status;size:16"` // PENDING, ASSIGNED, CANCELLED
	Attempts       int        `gorm:"column:attempts"`
	NextRunAt      time.Time  `gorm:"column:next_run_at"`
	QueuedAt       time.Time  `gorm:"column:queued_at"`
	LeaseUntil     *time.Time `gorm:"column:lease_until"`
	LeaseOwner     *string    `gorm:"column:lease_owner;size:64"`
	StaffID        *string    `gorm:"column:staff_id;size:32"`
	Notified       int8       `gorm:"column:notified"`
	CreatedAt      time.Time  `gorm:"column:created_at"`
	UpdatedAt      time.Time  `gorm:"column:updated_at"`
}

func (IMAssignTask) TableName() string { return "im_assign_task" }

type IMStaffProfile struct {
	ID             int64      `gorm:"column:id;primaryKey;autoIncrement"`
	StaffID        string     `gorm:"column:staff_id;size:32;uniqueIndex"`
	Status         string     `gorm:"column:status;size:16"` // AVAILABLE, AWAY
	Capacity       int        `gorm:"column:capacity"`
	Priority       int        `gorm:"column:priority"`
	SkillGroup     string     `gorm:"column:skill_group;size:32"`
	LastAssignedAt *time.Time `gorm:"column:last_assigned_at"`
	CreatedAt      time.Time  `gorm:"column:created_at"`
	UpdatedAt      time.Time  `gorm:"column:updated_at"`
}

func (IMStaffProfile) TableName() string { return "im_staff_profile" }

type IMAttachment struct {
	AttachmentID   string    `gorm:"column:attachment_id;size:32;primaryKey"`
	ConversationID string    `gorm:"column:conversation_id;size:32"`
	CustomerID     string    `gorm:"column:customer_id;size:32"`
	MessageID      *string   `gorm:"column:message_id;size:32"`
	Bucket         string    `gorm:"column:bucket;size:63"`
	ObjectKey      string    `gorm:"column:object_key;size:255"`
	Name           string    `gorm:"column:name;size:255"`
	Mime           string    `gorm:"column:mime;size:64"`
	Size           int64     `gorm:"column:size"`
	State          string    `gorm:"column:state;size:16"` // UPLOADING, READY, DELETING
	CreatedAt      time.Time `gorm:"column:created_at"`
}

func (IMAttachment) TableName() string { return "im_attachment" }

type FAQItem struct {
	ID              int64      `gorm:"column:id;primaryKey;autoIncrement"`
	FAQID           string     `gorm:"column:faq_id;size:32;uniqueIndex"`
	Source          string     `gorm:"column:source;size:32"`
	SourceFAQID     *string    `gorm:"column:source_faq_id;size:64"`
	Product         string     `gorm:"column:product;size:32"`
	Module          string     `gorm:"column:module;size:128"`
	Question        string     `gorm:"column:question;size:512"`
	QuestionNorm    string     `gorm:"column:question_norm;size:512"`
	AnswerShort     string     `gorm:"column:answer_short;size:512"`
	AnswerDetail    string     `gorm:"column:answer_detail"`
	Keywords        string     `gorm:"column:keywords;size:512"`
	SourceURL       string     `gorm:"column:source_url;size:512"`
	SourceArticle   string     `gorm:"column:source_article;size:256"`
	SourceArticleID string     `gorm:"column:source_article_id;size:32"`
	SourceUpdatedAt *time.Time `gorm:"column:source_updated_at"`
	SourceVersion   string     `gorm:"column:source_version;size:64"`
	QualityFlags    string     `gorm:"column:quality_flags;size:128"`
	Priority        int        `gorm:"column:priority"`
	Status          string     `gorm:"column:status;size:16"` // ENABLED, DISABLED
	NeedReview      bool       `gorm:"column:need_review"`
	CreatedAt       time.Time  `gorm:"column:created_at"`
	UpdatedAt       time.Time  `gorm:"column:updated_at"`
}

func (FAQItem) TableName() string { return "faq_item" }

type FAQVariant struct {
	ID           int64     `gorm:"column:id;primaryKey;autoIncrement"`
	VariantID    string    `gorm:"column:variant_id;size:32;uniqueIndex"`
	FAQID        string    `gorm:"column:faq_id;size:32;index"`
	Question     string    `gorm:"column:question;size:512"`
	QuestionNorm string    `gorm:"column:question_norm;size:512"`
	VariantType  string    `gorm:"column:variant_type;size:16"`
	Weight       int       `gorm:"column:weight"`
	Source       string    `gorm:"column:source;size:16"`
	Status       string    `gorm:"column:status;size:16"`
	CreatedAt    time.Time `gorm:"column:created_at"`
	UpdatedAt    time.Time `gorm:"column:updated_at"`
}

func (FAQVariant) TableName() string { return "faq_variant" }

type FAQIndexState struct {
	ID        int64      `gorm:"column:id;primaryKey;autoIncrement"`
	IndexName string     `gorm:"column:index_name;size:32;uniqueIndex"`
	Version   int64      `gorm:"column:version"`
	DocCount  int        `gorm:"column:doc_count"`
	BuiltAt   *time.Time `gorm:"column:built_at"`
	Status    string     `gorm:"column:status;size:16"`
}

func (FAQIndexState) TableName() string { return "faq_index_state" }

type FAQQueryLog struct {
	ID             int64     `gorm:"column:id;primaryKey;autoIncrement"`
	QueryID        string    `gorm:"column:query_id;size:32;uniqueIndex"`
	ConversationID string    `gorm:"column:conversation_id;size:32"`
	CustomerID     string    `gorm:"column:customer_id;size:32"`
	RawQuestion    string    `gorm:"column:raw_question;size:1000"`
	QuestionHash   string    `gorm:"column:question_hash;size:64"`
	MatchedFAQID   *string   `gorm:"column:matched_faq_id;size:32"`
	MatchType      string    `gorm:"column:match_type;size:16"`
	Score          *float64  `gorm:"column:score"`
	Top2Score      *float64  `gorm:"column:top2_score"`
	Confidence     *float64  `gorm:"column:confidence"`
	LatencyMs      int       `gorm:"column:latency_ms"`
	CreatedAt      time.Time `gorm:"column:created_at"`
}

func (FAQQueryLog) TableName() string { return "faq_query_log" }

type FAQFeedback struct {
	ID         int64     `gorm:"column:id;primaryKey;autoIncrement"`
	FeedbackID string    `gorm:"column:feedback_id;size:32;uniqueIndex"`
	FAQID      string    `gorm:"column:faq_id;size:32"`
	MessageID  string    `gorm:"column:message_id;size:32"`
	CustomerID string    `gorm:"column:customer_id;size:32"`
	Helpful    int8      `gorm:"column:helpful"`
	CreatedAt  time.Time `gorm:"column:created_at"`
}

func (FAQFeedback) TableName() string { return "faq_feedback" }

type SystemPrompt struct {
	PromptKey string    `gorm:"column:prompt_key;size:32;primaryKey"`
	Content   string    `gorm:"column:content"`
	UpdatedBy string    `gorm:"column:updated_by;size:32"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
}

func (SystemPrompt) TableName() string { return "system_prompt" }

type SystemPromptVersion struct {
	ID         string    `gorm:"column:id;size:32;primaryKey"`
	Type       string    `gorm:"column:type;size:32;index"`
	Name       string    `gorm:"column:name;size:128"`
	Content    string    `gorm:"column:content"`
	Enabled    int8      `gorm:"column:enabled"`
	ActiveType *string   `gorm:"column:active_type;->"` // MySQL 生成列，只读
	CreatedBy  string    `gorm:"column:created_by;size:32"`
	CreatedAt  time.Time `gorm:"column:created_at"`
}

func (SystemPromptVersion) TableName() string { return "system_prompt_version" }

type RagEvalDataset struct {
	ID          int64     `gorm:"column:id;primaryKey;autoIncrement"`
	DatasetID   string    `gorm:"column:dataset_id;size:32;uniqueIndex"`
	Name        string    `gorm:"column:name;size:128;uniqueIndex"`
	Description string    `gorm:"column:description;size:512"`
	CaseCount   int       `gorm:"column:case_count"`
	CreatedBy   string    `gorm:"column:created_by;size:32"`
	CreatedAt   time.Time `gorm:"column:created_at"`
	UpdatedAt   time.Time `gorm:"column:updated_at"`
}

func (RagEvalDataset) TableName() string { return "rag_eval_dataset" }

type RagEvalCase struct {
	ID               int64     `gorm:"column:id;primaryKey;autoIncrement"`
	CaseID           string    `gorm:"column:case_id;size:32;uniqueIndex"`
	DatasetID        string    `gorm:"column:dataset_id;size:32;index"`
	ExternalID       string    `gorm:"column:external_id;size:64"`
	Question         string    `gorm:"column:question;size:2000"`
	PreviousQuestion string    `gorm:"column:previous_question;size:1000"`
	ExpectedChannel  string    `gorm:"column:expected_channel;size:32"`
	ExpectedBehavior string    `gorm:"column:expected_behavior;size:32"`
	ExpectedFAQID    string    `gorm:"column:expected_faq_id;size:32"`
	GoldenDocID      string    `gorm:"column:golden_doc_id;size:128"`
	EvidenceJSON     string    `gorm:"column:evidence_json"`
	ReferenceAnswer  string    `gorm:"column:reference_answer"`
	AnswerCheck      string    `gorm:"column:answer_check;size:512"`
	Enabled          bool      `gorm:"column:enabled"`
	CreatedAt        time.Time `gorm:"column:created_at"`
	UpdatedAt        time.Time `gorm:"column:updated_at"`
}

func (RagEvalCase) TableName() string { return "rag_eval_case" }

type RagEvalRun struct {
	ID                 int64      `gorm:"column:id;primaryKey;autoIncrement"`
	RunID              string     `gorm:"column:run_id;size:32;uniqueIndex"`
	Name               string     `gorm:"column:name;size:128"`
	RunType            string     `gorm:"column:run_type;size:32"`
	ChannelMode        string     `gorm:"column:channel_mode;size:32"`
	IncludeFAQBridge   bool       `gorm:"column:include_faq_bridge"`
	DatasetID          *string    `gorm:"column:dataset_id;size:32"`
	Status             string     `gorm:"column:status;size:32"`
	TotalCases         int        `gorm:"column:total_cases"`
	GeneratedCases     int        `gorm:"column:generated_cases"`
	ScoredCases        int        `gorm:"column:scored_cases"`
	FailedCases        int        `gorm:"column:failed_cases"`
	MetricsJSON        string     `gorm:"column:metrics_json;size:512"`
	ConfigSnapshotJSON string     `gorm:"column:config_snapshot_json;type:longtext"`
	JudgeConfigJSON    string     `gorm:"column:judge_config_json"`
	SummaryJSON        string     `gorm:"column:summary_json;type:longtext"`
	ErrorMessage       string     `gorm:"column:error_message;size:512"`
	CreatedBy          string     `gorm:"column:created_by;size:32"`
	StartedAt          *time.Time `gorm:"column:started_at"`
	FinishedAt         *time.Time `gorm:"column:finished_at"`
	CreatedAt          time.Time  `gorm:"column:created_at"`
}

func (RagEvalRun) TableName() string { return "rag_eval_run" }

type RagEvalResult struct {
	ID                    int64     `gorm:"column:id;primaryKey;autoIncrement"`
	ResultID              string    `gorm:"column:result_id;size:32;uniqueIndex"`
	RunID                 string    `gorm:"column:run_id;size:32;index"`
	CaseID                *string   `gorm:"column:case_id;size:32"`
	ExternalID            string    `gorm:"column:external_id;size:64"`
	TraceID               *string   `gorm:"column:trace_id;size:32"`
	UserInput             string    `gorm:"column:user_input"`
	PreviousQuestion      string    `gorm:"column:previous_question;size:1000"`
	RewrittenQueriesJSON  string    `gorm:"column:rewritten_queries_json"`
	Intent                string    `gorm:"column:intent;size:32"`
	RetrievalStrategy     string    `gorm:"column:retrieval_strategy;size:32"`
	AgentTraceJSON        string    `gorm:"column:agent_trace_json;type:longtext"`
	ExpectedChannel       string    `gorm:"column:expected_channel;size:32"`
	ActualChannel         string    `gorm:"column:actual_channel;size:32"`
	RoutingMatched        *bool     `gorm:"column:routing_matched"`
	ExpectedBehavior      string    `gorm:"column:expected_behavior;size:32"`
	MatchedFAQID          *string   `gorm:"column:matched_faq_id;size:32"`
	FAQBridged            bool      `gorm:"column:faq_bridged"`
	AnswerStatus          string    `gorm:"column:answer_status;size:32"`
	AnswerText            string    `gorm:"column:answer_text;type:longtext"`
	ReferenceAnswer       string    `gorm:"column:reference_answer"`
	RetrievedContextsJSON string    `gorm:"column:retrieved_contexts_json;type:longtext"`
	UsedSourceIDsJSON     string    `gorm:"column:used_source_ids_json"`
	RerankStatus          string    `gorm:"column:rerank_status;size:32"`
	ElapsedMs             int64     `gorm:"column:elapsed_ms"`
	RerankMs              int64     `gorm:"column:rerank_ms"`
	SourceEvidencePassed  *bool     `gorm:"column:source_evidence_passed"`
	MissingEvidenceJSON   string    `gorm:"column:missing_evidence_json"`
	Faithfulness          *float64  `gorm:"column:faithfulness"`
	ResponseRelevancy     *float64  `gorm:"column:response_relevancy"`
	ContextPrecision      *float64  `gorm:"column:context_precision"`
	ContextRecall         *float64  `gorm:"column:context_recall"`
	FactualCorrectness    *float64  `gorm:"column:factual_correctness"`
	MetricDetailsJSON     string    `gorm:"column:metric_details_json;type:longtext"`
	ErrorsJSON            string    `gorm:"column:errors_json"`
	ReviewStatus          string    `gorm:"column:review_status;size:32"`
	ReviewNote            string    `gorm:"column:review_note;size:512"`
	CreatedAt             time.Time `gorm:"column:created_at"`
}

func (RagEvalResult) TableName() string { return "rag_eval_result" }

type RagEvalTrace struct {
	ID                    int64     `gorm:"column:id;primaryKey;autoIncrement"`
	TraceID               string    `gorm:"column:trace_id;size:32;uniqueIndex"`
	ConversationID        string    `gorm:"column:conversation_id;size:32"`
	SessionID             string    `gorm:"column:session_id;size:32"`
	UserMessageID         *string   `gorm:"column:user_message_id;size:32"`
	AIMessageID           *string   `gorm:"column:ai_message_id;size:32;index"`
	Channel               string    `gorm:"column:channel;size:32"`
	MatchedFAQID          *string   `gorm:"column:matched_faq_id;size:32"`
	FAQMatchType          string    `gorm:"column:faq_match_type;size:32"`
	FAQBridged            bool      `gorm:"column:faq_bridged"`
	UserQuestion          string    `gorm:"column:user_question;size:2000"`
	RewrittenQueriesJSON  string    `gorm:"column:rewritten_queries_json"`
	Intent                string    `gorm:"column:intent;size:32"`
	RetrievalStrategy     string    `gorm:"column:retrieval_strategy;size:32"`
	AgentTraceJSON        string    `gorm:"column:agent_trace_json;type:longtext"`
	RetrievedContextsJSON string    `gorm:"column:retrieved_contexts_json;type:longtext"`
	UsedSourceIDsJSON     string    `gorm:"column:used_source_ids_json"`
	AnswerText            string    `gorm:"column:answer_text;type:longtext"`
	AnswerStatus          string    `gorm:"column:answer_status;size:32"`
	RerankStatus          string    `gorm:"column:rerank_status;size:32"`
	PromptRevisionsJSON   string    `gorm:"column:prompt_revisions_json;size:512"`
	IndexSignature        string    `gorm:"column:index_signature;size:128"`
	ElapsedMs             int64     `gorm:"column:elapsed_ms"`
	RerankMs              int64     `gorm:"column:rerank_ms"`
	Feedback              string    `gorm:"column:feedback;size:16"`
	CreatedAt             time.Time `gorm:"column:created_at"`
}

func (RagEvalTrace) TableName() string { return "rag_eval_trace" }

type ScheduleTask struct {
	ID          int64      `gorm:"column:id;primaryKey;autoIncrement"`
	TaskID      string     `gorm:"column:task_id;size:32;uniqueIndex"`
	Cron        string     `gorm:"column:cron;size:64"`
	Script      string     `gorm:"column:script;size:64;index"`
	Status      string     `gorm:"column:status;size:16"` // ENABLED, DISABLED
	Description string     `gorm:"column:description;size:512"`
	NextRunAt   *time.Time `gorm:"column:next_run_at"`
	LastRunAt   *time.Time `gorm:"column:last_run_at"`
	UpdatedBy   string     `gorm:"column:updated_by;size:64"`
	CreatedAt   time.Time  `gorm:"column:created_at"`
	UpdatedAt   time.Time  `gorm:"column:updated_at"`
}

func (ScheduleTask) TableName() string { return "schedule_task" }

type ScheduleTaskLog struct {
	ID         int64      `gorm:"column:id;primaryKey;autoIncrement"`
	TaskID     string     `gorm:"column:task_id;size:32;index"`
	Script     string     `gorm:"column:script;size:64;index"`
	Pod        string     `gorm:"column:pod;size:128"`
	Status     string     `gorm:"column:status;size:16"` // SUCCESS, FAILED
	Result     string     `gorm:"column:result"`
	ExecutedAt time.Time  `gorm:"column:executed_at"`
	FinishedAt *time.Time `gorm:"column:finished_at"`
	ElapsedMs  int64      `gorm:"column:elapsed_ms"`
}

func (ScheduleTaskLog) TableName() string { return "schedule_task_log" }

type WorkOrder struct {
	ID                    int64      `gorm:"column:id;primaryKey;autoIncrement"`
	TicketNo              string     `gorm:"column:ticket_no;size:32;uniqueIndex"`
	CustomerID            string     `gorm:"column:customer_id;size:32;index"`
	ConversationID        string     `gorm:"column:conversation_id;size:32"`
	SessionID             string     `gorm:"column:session_id;size:32"`
	SourceMessageID       *string    `gorm:"column:source_message_id;size:32"`
	Domain                string     `gorm:"column:domain;size:16"` // INVOICE, BUG
	SceneCode             string     `gorm:"column:scene_code;size:32"`
	SceneName             string     `gorm:"column:scene_name;size:64"`
	TitleSummary          string     `gorm:"column:title_summary;size:200"`
	ModuleName            string     `gorm:"column:module_name;size:64"`
	Status                string     `gorm:"column:status;size:16"` // SUBMITTED, PROCESSING, COMPLETED, CLOSED, CANCELLED
	Progress              string     `gorm:"column:progress;size:512"`
	Result                string     `gorm:"column:result;size:1000"`
	PayloadJSON           string     `gorm:"column:payload_json;type:longtext"`
	AttachmentIDsJSON     string     `gorm:"column:attachment_ids_json"`
	AssignedStaffID       *string    `gorm:"column:assigned_staff_id;size:32"`
	CancelReason          *string    `gorm:"column:cancel_reason;size:64"`
	IdempotencyKey        string     `gorm:"column:idempotency_key;size:96;uniqueIndex"`
	BizDedupHash          string     `gorm:"column:biz_dedup_hash;size:64"`
	UnreadCustomerUpdates int        `gorm:"column:unread_customer_updates"`
	Version               int        `gorm:"column:version"`
	CreatedAt             time.Time  `gorm:"column:created_at"`
	UpdatedAt             time.Time  `gorm:"column:updated_at"`
	FinishedAt            *time.Time `gorm:"column:finished_at"`
}

func (WorkOrder) TableName() string { return "work_order" }

type WorkOrderEvent struct {
	ID              int64     `gorm:"column:id;primaryKey;autoIncrement"`
	EventID         string    `gorm:"column:event_id;size:32;uniqueIndex"`
	WorkOrderID     int64     `gorm:"column:work_order_id;index"`
	EventType       string    `gorm:"column:event_type;size:32"`
	ActorType       string    `gorm:"column:actor_type;size:16"`
	ActorID         string    `gorm:"column:actor_id;size:32"`
	SourceMessageID *string   `gorm:"column:source_message_id;size:32"`
	DiffJSON        string    `gorm:"column:diff_json;type:longtext"`
	Note            string    `gorm:"column:note;size:1000"`
	CreatedAt       time.Time `gorm:"column:created_at"`
}

func (WorkOrderEvent) TableName() string { return "work_order_event" }

type AgentTask struct {
	ID                  int64      `gorm:"column:id;primaryKey;autoIncrement"`
	TaskID              string     `gorm:"column:task_id;size:32;uniqueIndex"`
	ConversationID      string     `gorm:"column:conversation_id;size:32"`
	SessionID           string     `gorm:"column:session_id;size:32;index"`
	CustomerID          string     `gorm:"column:customer_id;size:32"`
	GenerationID        string     `gorm:"column:generation_id;size:64;index"`
	SourceMessageID     string     `gorm:"column:source_message_id;size:32"`
	Status              string     `gorm:"column:status;size:16"` // RUNNING, SUCCEEDED, FAILED, ABANDONED
	UserVisible         int8       `gorm:"column:user_visible"`
	CompensationScanned int8       `gorm:"column:compensation_scanned"`
	CreatedAt           time.Time  `gorm:"column:created_at"`
	UpdatedAt           time.Time  `gorm:"column:updated_at"`
	FinishedAt          *time.Time `gorm:"column:finished_at"`
}

func (AgentTask) TableName() string { return "agent_task" }

type AgentOperation struct {
	ID                 int64      `gorm:"column:id;primaryKey;autoIncrement"`
	OperationID        string     `gorm:"column:operation_id;size:128;uniqueIndex"`
	TaskID             string     `gorm:"column:task_id;size:32;index"`
	ConversationID     string     `gorm:"column:conversation_id;size:32"`
	SessionID          string     `gorm:"column:session_id;size:32"`
	CustomerID         string     `gorm:"column:customer_id;size:32"`
	GenerationID       string     `gorm:"column:generation_id;size:64"`
	SourceMessageID    string     `gorm:"column:source_message_id;size:32"`
	StepNo             int        `gorm:"column:step_no"`
	ToolName           string     `gorm:"column:tool_name;size:64"`
	OperationKind      string     `gorm:"column:operation_kind;size:32"`
	SideEffectLevel    string     `gorm:"column:side_effect_level;size:16"`
	ArgumentsDigest    string     `gorm:"column:arguments_digest;size:64"`
	ArgumentsSummary   string     `gorm:"column:arguments_summary;size:2000"`
	BusinessKey        string     `gorm:"column:business_key;size:128"`
	Status             string     `gorm:"column:status;size:16"` // PENDING, SUCCESS, FAILED, UNKNOWN, MANUAL, ABANDONED
	ResultObservation  string     `gorm:"column:result_observation;type:longtext"`
	ResultStatus       string     `gorm:"column:result_status;size:32"`
	ExternalRef        string     `gorm:"column:external_ref;size:64"`
	ErrorCode          string     `gorm:"column:error_code;size:64"`
	CompensationStatus string     `gorm:"column:compensation_status;size:16"` // NONE, PENDING, COMPENSATING, COMPENSATED, FAILED, MANUAL
	Attempts           int        `gorm:"column:attempts"`
	NextRetryAt        time.Time  `gorm:"column:next_retry_at"`
	LeaseUntil         *time.Time `gorm:"column:lease_until"`
	CreatedAt          time.Time  `gorm:"column:created_at"`
	UpdatedAt          time.Time  `gorm:"column:updated_at"`
}

func (AgentOperation) TableName() string { return "agent_operation" }

// 注册时要求显式声明表名，避免 GORM 按类型名推导复数表名。
func newTable[T interface{ TableName() string }]() *T { return new(T) }

// AllModels 每次返回独立的零值模型，供测试库建表。
func AllModels() []any {
	return []any{
		newTable[AdminUser](),
		newTable[CustomerUser](),

		newTable[IMConversation](),
		newTable[IMSession](),
		newTable[IMConversationMember](),
		newTable[IMMessage](),
		newTable[IMStaffNote](),
		newTable[IMDialogConfig](),
		newTable[IMWelcomeConfig](),
		newTable[IMOutbox](),
		newTable[IMAssignTask](),
		newTable[IMStaffProfile](),
		newTable[IMAttachment](),

		newTable[FAQItem](),
		newTable[FAQVariant](),
		newTable[FAQIndexState](),
		newTable[FAQQueryLog](),
		newTable[FAQFeedback](),

		newTable[SystemPrompt](),
		newTable[SystemPromptVersion](),

		newTable[RagEvalDataset](),
		newTable[RagEvalCase](),
		newTable[RagEvalRun](),
		newTable[RagEvalResult](),
		newTable[RagEvalTrace](),

		newTable[ScheduleTask](),
		newTable[ScheduleTaskLog](),

		newTable[WorkOrder](),
		newTable[WorkOrderEvent](),

		newTable[AgentTask](),
		newTable[AgentOperation](),
	}
}
