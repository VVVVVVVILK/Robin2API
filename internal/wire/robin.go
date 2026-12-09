package wire

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	// RobinOrigin 为上游 RobinService HTTP/2 gRPC 接入地址。
	RobinOrigin = "https://robinfrontend-pa.googleapis.com"
	// RPCProcessQuery 为流式对话生成 RPC 路径。
	RPCProcessQuery = "/assistant.mobile.robin.RobinService/ProcessQuery"
	// RPCGetUserStatus 查询账号订阅档位（需携带能力位 529）。
	RPCGetUserStatus = "/assistant.mobile.robin.RobinService/GetUserStatus"
	// RPCGetUsageInfo 查询账号额度窗口信息。
	RPCGetUsageInfo = "/assistant.mobile.robin.RobinService/GetUsageInfo"
	// RPCGetTermsVersion 查询服务条款版本号。
	RPCGetTermsVersion = "/assistant.mobile.robin.RobinService/GetTermsOfServiceVersion"
	// RPCAcceptTerms 提交服务条款确认。
	RPCAcceptTerms = "/assistant.mobile.robin.RobinService/AcceptTermsOfService"
	// RPCDeleteConversation 清理单次临时对话记录。
	RPCDeleteConversation = "/assistant.mobile.robin.RobinService/DeleteConversation"

	// RobinCompatVersion 为请求元数据中的协议兼容版本号。
	RobinCompatVersion = "1.135.1.1291"
	// UserAgent 为本网关访问上游接口时使用的标识。
	UserAgent = "Robin2API/1.0"

	// CapabilityUserTier 开启响应中的订阅档位字段。
	CapabilityUserTier uint64 = 529
	// CapabilityClientTools 与 CapabilityClientFnCall 声明客户端原生工具能力。
	CapabilityClientTools  uint64 = 668
	CapabilityClientFnCall uint64 = 669

	// MaxImageAttachments 限制单轮附加图片数量。
	MaxImageAttachments = 256
	// MaxContinuationBytes 限制会话游标字节长度。
	MaxContinuationBytes = 64 * 1024
	// MaxConversationIDLen 限制会话 ID 长度。
	MaxConversationIDLen = 256
)

// RequestMetadata 描述附加在 RobinService RPC 上的客户端元数据。
type RequestMetadata struct {
	ClientType                 uint64
	LanguageCode               string
	InterfaceLanguageCode      string
	ClientVersion              string
	ClientInstanceID           string
	TriggerType                *uint64
	UISource                   *uint64
	ClientFunctionCapabilities bool
	SubscriptionTierCapability bool
}

// DefaultMetadata 构造带随机 UUID 的默认请求元数据。
func DefaultMetadata() RequestMetadata {
	trig := uint64(1)
	ui := uint64(1)
	return RequestMetadata{
		ClientType:            21,
		LanguageCode:          "en",
		InterfaceLanguageCode: "en",
		ClientVersion:         RobinCompatVersion,
		ClientInstanceID:      NewUUIDv4(),
		TriggerType:           &trig,
		UISource:              &ui,
	}
}

// NewUUIDv4 generates a random RFC 4122 UUID v4 string.
func NewUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		binary.BigEndian.Uint32(b[0:4]),
		binary.BigEndian.Uint16(b[4:6]),
		binary.BigEndian.Uint16(b[6:8]),
		binary.BigEndian.Uint16(b[8:10]),
		b[10:16],
	)
}

// EncodeRequestMetadata 将 RequestMetadata 序列化为 protobuf 字节。
func EncodeRequestMetadata(meta RequestMetadata) ([]byte, error) {
	if meta.ClientType > 255 {
		return nil, errors.New("wire: invalid clientType")
	}
	var parts [][]byte
	if meta.TriggerType != nil {
		parts = append(parts, FieldBytes(1, FieldVarint(1, *meta.TriggerType)))
	}
	if meta.InterfaceLanguageCode != "" {
		parts = append(parts, FieldBytes(2, FieldString(1, meta.InterfaceLanguageCode)))
	}
	if meta.ClientVersion != "" {
		parts = append(parts, FieldBytes(3, FieldString(1, meta.ClientVersion)))
	}
	parts = append(parts, FieldVarint(4, meta.ClientType))
	if meta.LanguageCode != "" {
		parts = append(parts, FieldString(7, meta.LanguageCode))
	}
	if meta.UISource != nil {
		parts = append(parts, FieldVarint(5, *meta.UISource))
	}
	var caps []byte
	if meta.SubscriptionTierCapability {
		caps = AppendVarint(caps, CapabilityUserTier)
	}
	if meta.ClientFunctionCapabilities {
		caps = AppendVarint(caps, CapabilityClientTools)
		caps = AppendVarint(caps, CapabilityClientFnCall)
	}
	if len(caps) > 0 {
		parts = append(parts, FieldBytes(6, FieldBytes(2, caps)))
	}
	if meta.ClientInstanceID != "" {
		parts = append(parts, FieldString(23, meta.ClientInstanceID))
	}
	return Concat(parts...), nil
}

// ImageBlobRef 表示已上传到对象存储的图片引用。
type ImageBlobRef struct {
	BlobID   string
	MimeType string
}

// TurnIdentifiers 标识上游会话上下文的对话与父消息 ID。
type TurnIdentifiers struct {
	ConversationID   string
	ParentRequestID  string
	ParentResponseID string
}

// TurnOptions 配置单次 ProcessQuery 生成请求的协议参数。
type TurnOptions struct {
	UserText            string
	SystemText          string
	Images              []ImageBlobRef
	ModeCategory        *uint64 // nil 时省略字段 47（供 gemini-auto 自动模式使用）
	ThinkingLevel       *uint64 // nil 时省略字段 48（供 gemini-auto 自动模式使用）
	SmartModelSelection bool
	TemporaryChat       bool
	AllowNativeTools    bool
	Continuation        []byte // 上游返回的 1014 会话续聊游标字节
	Identifiers         *TurnIdentifiers
	Metadata            *RequestMetadata
	TurnSequence        uint64
}

func mimeExtension(mime string) (string, bool) {
	switch mime {
	case "image/png":
		return "png", true
	case "image/jpeg":
		return "jpg", true
	case "image/webp":
		return "webp", true
	default:
		return "", false
	}
}

func validateBlobID(id string) bool {
	if id == "" || len(id) > 4096 || !utf8.ValidString(id) {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if c <= 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

// BuildClientGenerate 编码内层 ClientGenerateRequest 消息体。
func BuildClientGenerate(opts TurnOptions) ([]byte, error) {
	if !utf8.ValidString(opts.UserText) {
		return nil, errors.New("wire: invalid UTF-8 in user text")
	}
	if len(opts.Images) > MaxImageAttachments {
		return nil, errors.New("wire: too many image attachments")
	}
	if opts.AllowNativeTools && len(opts.Images) > 0 {
		return nil, errors.New("wire: native tools cannot combine with image attachments")
	}

	queryParts := [][]byte{FieldString(1, opts.UserText)}
	for i, img := range opts.Images {
		ext, ok := mimeExtension(img.MimeType)
		if !ok || !validateBlobID(img.BlobID) {
			return nil, errors.New("wire: invalid image blob attachment")
		}
		blob := Concat(
			FieldString(1, img.BlobID),
			FieldVarint(2, 1),
			FieldString(3, img.MimeType),
			FieldVarint(4, 1),
		)
		att := Concat(
			FieldBytes(1, blob),
			FieldString(2, fmt.Sprintf("image-%d.%s", i+1, ext)),
		)
		queryParts = append(queryParts, FieldBytes(3, att))
	}

	var fields [][]byte
	fields = append(fields, FieldBytes(1, Concat(queryParts...)))

	if opts.Identifiers != nil {
		var ids [][]byte
		if opts.Identifiers.ConversationID != "" {
			ids = append(ids, FieldString(1, opts.Identifiers.ConversationID))
		}
		if opts.Identifiers.ParentRequestID != "" {
			ids = append(ids, FieldString(2, opts.Identifiers.ParentRequestID))
		}
		if opts.Identifiers.ParentResponseID != "" {
			ids = append(ids, FieldString(3, opts.Identifiers.ParentResponseID))
		}
		if len(ids) > 0 {
			fields = append(fields, FieldBytes(4, Concat(ids...)))
		}
	}

	fields = append(fields, FieldVarint(5, 1))

	meta := DefaultMetadata()
	if opts.Metadata != nil {
		meta = *opts.Metadata
	}
	metaBytes, err := EncodeRequestMetadata(meta)
	if err != nil {
		return nil, err
	}
	fields = append(fields, FieldBytes(13, metaBytes))

	disableNative := uint64(1)
	if opts.AllowNativeTools {
		disableNative = 0
	}
	fields = append(fields, FieldVarint(15, disableNative))

	if opts.SystemText != "" {
		if !utf8.ValidString(opts.SystemText) {
			return nil, errors.New("wire: invalid UTF-8 in system text")
		}
		fields = append(fields, FieldBytes(29, FieldString(4, opts.SystemText)))
	}

	if opts.TemporaryChat {
		fields = append(fields, FieldVarint(31, 1))
	}

	// 策略标记：关闭超额计费（55=0），按需开启智能路由（56）。
	fields = append(fields, FieldVarint(55, 0))
	smartFlag := uint64(0)
	if opts.SmartModelSelection {
		smartFlag = 1
	}
	fields = append(fields, FieldVarint(56, smartFlag))

	if opts.ModeCategory != nil {
		if *opts.ModeCategory > 255 {
			return nil, errors.New("wire: invalid mode category")
		}
		fields = append(fields, FieldVarint(47, *opts.ModeCategory))
	}
	if opts.ThinkingLevel != nil {
		if *opts.ThinkingLevel > 4 {
			return nil, errors.New("wire: invalid thinking level")
		}
		fields = append(fields, FieldVarint(48, *opts.ThinkingLevel))
	}

	out := Concat(fields...)
	if len(out) > MaxMessageBytes {
		return nil, errors.New("wire: ClientGenerateRequest exceeds 16 MiB")
	}
	return out, nil
}

// BuildTurnWire 组装 ProcessQuery 所需的 3 帧 gRPC HTTP/2 请求体。
func BuildTurnWire(opts TurnOptions) ([]byte, error) {
	if opts.TurnSequence == 0 {
		opts.TurnSequence = 1
	}
	meta := DefaultMetadata()
	if opts.Metadata != nil {
		meta = *opts.Metadata
	}
	opts.Metadata = &meta
	metaBytes, err := EncodeRequestMetadata(meta)
	if err != nil {
		return nil, err
	}
	template, err := BuildClientGenerate(opts)
	if err != nil {
		return nil, err
	}

	var initParts [][]byte
	initParts = append(initParts, FieldBytes(1, metaBytes))
	if len(opts.Continuation) > 0 {
		if len(opts.Continuation) > MaxContinuationBytes {
			return nil, errors.New("wire: continuation token exceeds budget")
		}
		initParts = append(initParts, FieldBytes(6, opts.Continuation))
	}
	initParts = append(initParts, FieldBytes(1001, FieldBytes(1, template)))
	initParts = append(initParts, FieldBytes(1004, nil))

	frame1Body := Concat(FieldVarint(1, opts.TurnSequence), FieldBytes(1000, Concat(initParts...)))
	frame1, err := FrameGRPC(frame1Body)
	if err != nil {
		return nil, err
	}

	frame2Body := Concat(FieldVarint(1, 1), FieldBytes(1007, FieldString(1, opts.UserText)))
	frame2, err := FrameGRPC(frame2Body)
	if err != nil {
		return nil, err
	}

	frame3Body := Concat(FieldVarint(1, 1), FieldBytes(1007, FieldBytes(2, nil)))
	frame3, err := FrameGRPC(frame3Body)
	if err != nil {
		return nil, err
	}

	total := len(frame1) + len(frame2) + len(frame3)
	if total > MaxMessageBytes {
		return nil, errors.New("wire: combined turn payload exceeds 16 MiB")
	}
	return Concat(frame1, frame2, frame3), nil
}

// OutputShape 记录响应中非正文辅助通道的观测形态。
type OutputShape struct {
	ShareableTextBytes  int
	ThoughtsPresent     bool
	ThoughtBytes        int
	StructuredPresent   bool
	RefusalPresent      bool
	CompletenessState   *uint64
}

// GenerateFrame 保存单帧 ProcessQuery 响应（扩展 1003）解码出的核心字段。
type GenerateFrame struct {
	ResponseID           string
	Text                 string
	HasText              bool
	ConversationID       string
	RequestID            string
	Completed            bool
	Fallback             *uint64
	Attribution          string
	DowngradeCode        *uint64
	ResolvedModeCategory *uint64
	ThinkingLevel        *uint64
	ModeVariantID        string
	RoutingVariantID     string
	HasToolOperations    bool
	Shape                OutputShape
	RawClientBytes       []byte
	ParsedClientFields   []RawField
}

// ContinuationHandle 保存扩展字段 1014 解码出的续聊游标。
type ContinuationHandle struct {
	ConversationID           string
	SessionContinuationToken []byte
	RawBytes                 []byte
}

// DecodeContinuationFrame 提取响应帧中的扩展 1014 会话游标（若存在）。
func DecodeContinuationFrame(frameBytes []byte) (*ContinuationHandle, error) {
	if len(frameBytes) > MaxMessageBytes {
		return nil, errors.New("wire: frame exceeds budget")
	}
	outer, err := Parse(frameBytes)
	if err != nil {
		return nil, err
	}
	ext, err := FindOne(outer, 1014, WireBytes)
	if err != nil || ext == nil {
		return nil, err
	}
	wrapper, err := Parse(ext.Payload)
	if err != nil {
		return nil, err
	}
	raw, err := FindOne(wrapper, 1, WireBytes)
	if err != nil || raw == nil || len(raw.Payload) == 0 || len(raw.Payload) > MaxContinuationBytes {
		return nil, err
	}
	ids, err := Parse(raw.Payload)
	if err != nil {
		return nil, err
	}
	convField, err := FindOne(ids, 1, WireBytes)
	if err != nil || convField == nil || !utf8.Valid(convField.Payload) {
		return nil, err
	}
	convID := string(convField.Payload)
	if convID == "" || len(convID) > MaxConversationIDLen {
		return nil, nil
	}
	var token []byte
	if tokField, err := FindOne(ids, 2, WireBytes); err == nil && tokField != nil {
		token = append([]byte(nil), tokField.Payload...)
	}
	return &ContinuationHandle{
		ConversationID:           convID,
		SessionContinuationToken: token,
		RawBytes:                 append([]byte(nil), raw.Payload...),
	}, nil
}

// DecodeGenerateFrame 解析 ProcessQuery 响应帧中的 1003 生成内容；不含 1003 时返回 (nil, nil)。
func DecodeGenerateFrame(frameBytes []byte) (*GenerateFrame, error) {
	if len(frameBytes) > MaxMessageBytes {
		return nil, errors.New("wire: response frame exceeds budget")
	}
	outer, err := Parse(frameBytes)
	if err != nil {
		return nil, err
	}
	wrapper, err := FindOne(outer, 1003, WireBytes)
	if err != nil {
		return nil, err
	}
	if wrapper == nil {
		return nil, nil
	}
	wrapperFields, err := Parse(wrapper.Payload)
	if err != nil {
		return nil, err
	}
	clientField, err := FindOne(wrapperFields, 1, WireBytes)
	if err != nil {
		return nil, err
	}
	if clientField == nil {
		return nil, nil
	}
	fields, err := Parse(clientField.Payload)
	if err != nil {
		return nil, err
	}

	out := &GenerateFrame{
		RawClientBytes:     clientField.Payload,
		ParsedClientFields: fields,
	}

	if len(FindAll(fields, 7)) > 0 {
		out.HasToolOperations = true
	}

	// Refusal markers at fields 13 or 17.
	if f13, err := FindOne(fields, 13, WireBytes); err == nil && f13 != nil {
		out.Shape.RefusalPresent = true
	}
	if f17, err := FindOne(fields, 17, WireBytes); err == nil && f17 != nil {
		out.Shape.RefusalPresent = true
	}

	// Response identifiers (field 2).
	if idsField, err := FindOne(fields, 2, WireBytes); err != nil {
		return nil, err
	} else if idsField != nil {
		idFields, err := Parse(idsField.Payload)
		if err != nil {
			return nil, err
		}
		if c, err := FindOne(idFields, 1, WireBytes); err != nil {
			return nil, err
		} else if c != nil && utf8.Valid(c.Payload) {
			out.ConversationID = string(c.Payload)
		}
		if r, err := FindOne(idFields, 2, WireBytes); err != nil {
			return nil, err
		} else if r != nil && utf8.Valid(r.Payload) {
			out.RequestID = string(r.Payload)
		}
	}

	// ModelResponse (field 1).
	if modelField, err := FindOne(fields, 1, WireBytes); err != nil {
		return nil, err
	} else if modelField != nil {
		mf, err := Parse(modelField.Payload)
		if err != nil {
			return nil, err
		}
		if rid, err := FindOne(mf, 1, WireBytes); err != nil {
			return nil, err
		} else if rid != nil {
			if len(rid.Payload) > 4096 || !utf8.Valid(rid.Payload) {
				return nil, errors.New("wire: invalid responseId")
			}
			out.ResponseID = string(rid.Payload)
		}
		if disp, err := FindOne(mf, 2, WireBytes); err != nil {
			return nil, err
		} else if disp != nil {
			df, err := Parse(disp.Payload)
			if err != nil {
				return nil, err
			}
			if txt, err := FindOne(df, 1, WireBytes); err != nil {
				return nil, err
			} else if txt != nil {
				if !utf8.Valid(txt.Payload) {
					return nil, errors.New("wire: invalid UTF-8 in model text")
				}
				out.Text = string(txt.Payload)
				out.HasText = true
			}
		}
		// 检查分享文本、思考内容与结构化通道，用于空回复校验。
		if sh, err := FindOne(mf, 7, WireBytes); err == nil && sh != nil {
			out.Shape.ShareableTextBytes = len(sh.Payload)
		}
		if th, err := FindOne(mf, 12, WireBytes); err == nil && th != nil {
			if tf, err := Parse(th.Payload); err == nil {
				tBytes := 0
				if tt, err := FindOne(tf, 1, WireBytes); err == nil && tt != nil {
					tBytes += len(tt.Payload)
				}
				for _, item := range tf {
					if item.Number == 3 && item.Wire == WireBytes {
						tBytes += len(item.Payload)
					}
				}
				out.Shape.ThoughtBytes += tBytes
				if tBytes > 0 {
					out.Shape.ThoughtsPresent = true
				}
			}
		}
		for _, item := range mf {
			if item.Number == 16 && item.Wire == WireBytes {
				out.Shape.ThoughtBytes += len(item.Payload)
			}
			switch item.Number {
			case 4, 5, 13, 21, 23, 24, 25:
				if len(item.Payload) > 0 {
					out.Shape.StructuredPresent = true
				}
			}
		}
		if cf, err := FindOne(mf, 19, WireVarint); err == nil && cf != nil {
			if cv, err := ScalarUint64(cf); err == nil && cv <= 0x7fffffff {
				out.Shape.CompletenessState = &cv
			}
		}
	}

	if f9, err := FindOne(fields, 9, WireVarint); err != nil {
		return nil, err
	} else if f9 != nil {
		v, err := ScalarUint64(f9)
		if err != nil || v > 1 {
			return nil, errors.New("wire: invalid completed flag")
		}
		out.Completed = v == 1
	}

	if f11, err := FindOne(fields, 11, WireVarint); err != nil {
		return nil, err
	} else if f11 != nil {
		v, err := ScalarUint64(f11)
		if err != nil || v > 1 {
			return nil, errors.New("wire: invalid fallback flag")
		}
		out.Fallback = &v
	}

	if f30, err := FindOne(fields, 30, WireBytes); err != nil {
		return nil, err
	} else if f30 != nil {
		if len(f30.Payload) > 4096 || !utf8.Valid(f30.Payload) {
			return nil, errors.New("wire: invalid attribution string")
		}
		out.Attribution = string(f30.Payload)
	}

	if f31, err := FindOne(fields, 31, WireVarint); err != nil {
		return nil, err
	} else if f31 != nil {
		v, err := ScalarUint64(f31)
		if err != nil {
			return nil, err
		}
		out.DowngradeCode = &v
	}

	if f39, err := FindOne(fields, 39, WireBytes); err == nil && f39 != nil && utf8.Valid(f39.Payload) {
		out.ModeVariantID = string(f39.Payload)
	}
	if f40, err := FindOne(fields, 40, WireBytes); err == nil && f40 != nil && utf8.Valid(f40.Payload) {
		out.RoutingVariantID = string(f40.Payload)
	}

	if f41, err := FindOne(fields, 41, WireVarint); err != nil {
		return nil, err
	} else if f41 != nil {
		v, err := ScalarUint64(f41)
		if err != nil {
			return nil, err
		}
		out.ResolvedModeCategory = &v
	}

	if f42, err := FindOne(fields, 42, WireVarint); err != nil {
		return nil, err
	} else if f42 != nil {
		v, err := ScalarUint64(f42)
		if err != nil {
			return nil, err
		}
		out.ThinkingLevel = &v
	}

	return out, nil
}

// BuildDeleteConversationRequest 编码 DeleteConversation 请求消息。
func BuildDeleteConversationRequest(conversationID string) ([]byte, error) {
	if conversationID == "" || len(conversationID) > MaxConversationIDLen || strings.ContainsAny(conversationID, " \t\r\n") {
		return nil, errors.New("wire: invalid conversation ID")
	}
	return FieldString(1, conversationID), nil
}
