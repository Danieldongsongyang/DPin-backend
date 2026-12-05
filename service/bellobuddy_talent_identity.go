package service

import (
	"context"
	"slices"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

// 上传回执仍属于原槽位；飞书人才行只在真实招聘账号、岗位和候选人均相同时复用。
type resumeTalentIdentity struct {
	keys        map[string]bool
	accounts    map[string]bool
	fields      map[string]any
	scopes      []model.BelloBuddyResumeScope
	knownRecord string
}

func (engine *BelloBuddyResumeEngine) talentIdentity(account *model.BelloBuddyAccount, job *model.BelloBuddyJob, user *model.User, mapping *model.BelloBuddyResumeJobMap, candidateID, scopeKey string) (*resumeTalentIdentity, error) {
	mappings, accounts, err := engine.jobIdentityMappings(account, job, user.Id)
	if err != nil {
		return nil, err
	}
	mapIDs := []int{mapping.ID}
	keys := map[string]bool{scopeKey: true}
	for _, alias := range mappings {
		if alias.RecordID == mapping.RecordID {
			// 测评可能先建人才行，尚没有附件归档 scope，也必须查到它。
			keys[model.BelloBuddyIdentityHash(alias.MapKey+"\x00"+candidateID)] = true
			if !slices.Contains(mapIDs, alias.ID) {
				mapIDs = append(mapIDs, alias.ID)
			}
		}
	}
	var scopes []model.BelloBuddyResumeScope
	if err := engine.DB.Where("user_id = ? AND job_map_id IN ? AND candidate_id = ?", user.Id, mapIDs, candidateID).Order("id").Find(&scopes).Error; err != nil {
		return nil, err
	}
	target := engine.Config.Target
	identity := &resumeTalentIdentity{keys: keys, accounts: accounts, fields: map[string]any{
		target.Fields["owner"]: user.Username, target.Fields["platform"]: account.Platform,
		target.Fields["candidate_id"]: candidateID, target.Fields["job_link"]: []map[string]any{{"id": mapping.RecordID}},
	}}
	for _, scope := range scopes {
		// MySQL 的文本比较可能忽略大小写，平台编号仍须精确相同。
		if scope.CandidateID != candidateID {
			continue
		}
		identity.keys[scope.ScopeKey] = true
		identity.scopes = append(identity.scopes, scope)
		// 已有重复行不自动删除或迁移；新槽位优先复用最早登记的人才行。
		if identity.knownRecord == "" && scope.RecordID != "" {
			identity.knownRecord = scope.RecordID
		}
	}
	return identity, nil
}

func (identity *resumeTalentIdentity) matches(record *FeishuArchiveRecord, target FeishuArchiveTarget) bool {
	return len(identity.differences(record, target)) == 0
}

// Diagnostics contain field names and failure categories, never candidate values or credentials.
type resumeTalentEvidenceDifference struct {
	Field  string `json:"field"`
	Reason string `json:"reason"`
}

func (identity *resumeTalentIdentity) differences(record *FeishuArchiveRecord, target FeishuArchiveTarget) []resumeTalentEvidenceDifference {
	if record == nil {
		return []resumeTalentEvidenceDifference{{Field: "record", Reason: "missing"}}
	}
	differences := []resumeTalentEvidenceDifference{}
	fields := make([]string, 0, len(identity.fields))
	for field := range identity.fields {
		fields = append(fields, field)
	}
	slices.Sort(fields)
	for _, field := range fields {
		name := field
		for _, semantic := range []string{"owner", "platform", "candidate_id", "job_link"} {
			if target.Fields[semantic] == field {
				name = semantic
				break
			}
		}
		expected := identity.fields[field]
		actual := record.Fields[field]
		if feishuCellEquals(actual, expected) {
			continue
		}
		reason := "value_mismatch"
		if actual == nil || actual == "" {
			reason = "missing"
		} else if _, text := expected.(string); text {
			if _, valid := actual.(string); !valid {
				reason = "type_mismatch"
			}
		}
		differences = append(differences, resumeTalentEvidenceDifference{Field: name, Reason: reason})
	}
	for _, evidence := range []struct {
		name     string
		accepted map[string]bool
	}{{"archive_key", identity.keys}, {"account_id", identity.accounts}} {
		actual := record.Fields[target.Fields[evidence.name]]
		value, valid := actual.(string)
		if valid && evidence.accepted[value] {
			continue
		}
		reason := "value_mismatch"
		if actual == nil || valid && value == "" {
			reason = "missing"
		} else if !valid {
			reason = "type_mismatch"
		}
		differences = append(differences, resumeTalentEvidenceDifference{Field: evidence.name, Reason: reason})
	}
	return differences
}

func (engine *BelloBuddyResumeEngine) guardTalentConfirmation(ctx context.Context, task *model.BelloBuddyResumeArchive) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := engine.guardLease(ctx, task.ID); err != nil {
		return err
	}
	return engine.requireUpload(task)
}

// Only reread the same record. Creation, metadata writes and uploads are outside this loop.
func (engine *BelloBuddyResumeEngine) confirmTalentRecord(ctx context.Context, task *model.BelloBuddyResumeArchive, identity *resumeTalentIdentity, recordID string) (*FeishuArchiveRecord, error) {
	delays := [...]time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
	for read := 0; read <= len(delays); read++ {
		if read > 0 {
			timer := time.NewTimer(delays[read-1])
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
		if err := engine.guardTalentConfirmation(ctx, task); err != nil {
			return nil, err
		}
		record, err := engine.Backend.Get(ctx, engine.Config.Target.TalentTable, recordID)
		if guardErr := engine.guardTalentConfirmation(ctx, task); guardErr != nil {
			return nil, guardErr
		}
		if err != nil && resumeFailureCode(err) != "FEISHU_RECORD_MISSING" {
			return nil, err
		}
		differences := identity.differences(record, engine.Config.Target)
		if record != nil && record.ID != recordID {
			differences = append(differences, resumeTalentEvidenceDifference{Field: "record_id", Reason: "value_mismatch"})
		}
		if err == nil && len(differences) == 0 {
			if read > 0 {
				data, _ := common.Marshal(map[string]any{"archive_id": task.ArchiveID, "record_id": recordID, "read": read + 1, "max_reads": len(delays) + 1, "result": "confirmed"})
				common.SysLog("resume talent confirmation: " + string(data))
			}
			return record, nil
		}
		code := "TALENT_RECORD_EVIDENCE_CONFLICT"
		if err != nil {
			code = resumeFailureCode(err)
		}
		data, _ := common.Marshal(map[string]any{"archive_id": task.ArchiveID, "record_id": recordID, "read": read + 1, "max_reads": len(delays) + 1, "result": "not_confirmed", "differences": differences, "code": code})
		common.SysLog("resume talent confirmation: " + string(data))
		if read == len(delays) {
			if err != nil {
				return nil, err
			}
			return nil, resumeUnknown("TALENT_RECORD_EVIDENCE_CONFLICT")
		}
	}
	return nil, resumeUnknown("TALENT_RECORD_EVIDENCE_CONFLICT")
}

// 查不到才允许建行；查询失败或身份冲突不能被当作“没有应聘者”。
func (engine *BelloBuddyResumeEngine) findTalent(ctx context.Context, identity *resumeTalentIdentity, recordID string) (*FeishuArchiveRecord, error) {
	if recordID == "" {
		recordID = identity.knownRecord
	}
	target := engine.Config.Target
	if recordID != "" {
		record, err := engine.Backend.Get(ctx, target.TalentTable, recordID)
		if err != nil {
			return nil, err
		}
		if !identity.matches(record, target) {
			return nil, resumeUnknown("TALENT_RECORD_CHANGED")
		}
		return record, nil
	}
	keys := make([]string, 0, len(identity.keys))
	for key := range identity.keys {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	var selected *FeishuArchiveRecord
	for _, key := range keys {
		records, err := engine.Backend.Search(ctx, target.TalentTable, target.Fields["archive_key"], key)
		if err != nil {
			return nil, err
		}
		for _, record := range records {
			if !identity.matches(&record, target) {
				return nil, resumeUnknown("TALENT_IDENTITY_AMBIGUOUS")
			}
			if selected == nil || record.ID < selected.ID {
				selected = &record
			}
		}
	}
	return selected, nil
}
