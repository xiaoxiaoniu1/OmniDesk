package im

import (
	"context"
	"slices"
	"strings"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
)

// AddNote 新增坐席内部备注（不占大会话消息 seq，通过 SkipSessionID 推给同一坐席的其他标签页）。
func (s *ChatService) AddNote(ctx context.Context, staffID, conversationID, content, originSessionID string) (*ws.NoteWire, error) {
	text, err := RequireText(content, s.noteMaxLength())
	if err != nil {
		return nil, err
	}
	skipID := ""
	if IsValidID(originSessionID) {
		skipID = originSessionID
	}

	var note ws.NoteWire
	err = s.transact(ctx, conversationID, func(t *conversationTx) error {
		if err := t.requireServing(staffID); err != nil {
			return err
		}
		row := model.IMStaffNote{
			NoteID: ids.NewID(), ConversationID: t.conv.ConversationID, SessionID: t.human.SessionID,
			StaffID: staffID, Content: text, CreatedAt: t.now,
		}
		if err := t.db.Create(&row).Error; err != nil {
			return err
		}
		t.touch(t.human, t.now)
		note = noteWire(row)
		return t.emit(ws.BuildStaffNoteCreated(note), ws.AudienceAssigned, staffID, skipID, nil)
	})
	if err != nil {
		return nil, err
	}
	return &note, nil
}

func noteWire(row model.IMStaffNote) ws.NoteWire {
	return ws.NoteWire{
		NoteID: row.NoteID, ConversationID: row.ConversationID, SessionID: row.SessionID,
		StaffID: row.StaffID, Content: row.Content, ServerTime: row.CreatedAt.UnixMilli(),
	}
}

// ListNotes 按 before_id 锚点分页查询坐席内部备注，页内按创建时间升序返回。
func (s *ChatService) ListNotes(ctx context.Context, staffID, conversationID, beforeNoteID string, limit int) ([]NoteDTO, error) {
	conv, err := s.requireReadable(ctx, port.ActorStaff, staffID, conversationID)
	if err != nil {
		return nil, err
	}

	db := s.db.WithContext(ctx)
	q := db.Where("conversation_id = ?", conv.ConversationID)
	if id := strings.TrimSpace(beforeNoteID); id != "" {
		var anchor model.IMStaffNote
		if err := db.Where("conversation_id = ? AND note_id = ?", conv.ConversationID, id).Take(&anchor).Error; err != nil {
			return nil, missingAs(err, errcode.IllegalParam("备注不存在"))
		}
		q = q.Where("(created_at < ? OR (created_at = ? AND id < ?))", anchor.CreatedAt, anchor.CreatedAt, anchor.ID)
	}
	var rows []model.IMStaffNote
	if err := q.Order("created_at DESC, id DESC").Limit(s.clampLimit(limit)).Find(&rows).Error; err != nil {
		return nil, err
	}
	slices.Reverse(rows)
	out := make([]NoteDTO, 0, len(rows))
	for _, r := range rows {
		out = append(out, NoteDTO(noteWire(r)))
	}
	return out, nil
}
