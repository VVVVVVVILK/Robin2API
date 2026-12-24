package oauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vilk/robin2api/internal/wire"
)

// SubscriptionInfo 记录上游 GetUserStatus 返回的账号订阅等级信息。
type SubscriptionInfo struct {
	Source         string `json:"source"`
	Provider       string `json:"provider,omitempty"`
	RPC            string `json:"rpc,omitempty"`
	Status         string `json:"status"` // unqueried | ok | missing | error
	Tier           string `json:"tier"`   // free | plus | pro | ultra | ultra_pro | unknown
	NativeTier     *int   `json:"native_tier,omitempty"`
	NativeTierName string `json:"native_tier_name,omitempty"`
	IsForced       *bool  `json:"is_forced,omitempty"`
	UpdatedAt      string `json:"updated_at,omitempty"`
	LastAttemptAt  string `json:"last_attempt_at,omitempty"`
	ErrorCode      string `json:"error_code,omitempty"`
}

// IsDeepExcludedTier 判断订阅等级是否默认排除深度推理模型。
func IsDeepExcludedTier(tier string) bool {
	return tier == "free" || tier == "plus"
}

// ConfirmedTier 返回账号已确认的规范订阅等级（free | plus | pro | ultra | unknown）。
// 探测失败、缺失或尚未探测时统一视为 unknown；ultra_pro 归入 ultra。
func (s SubscriptionInfo) ConfirmedTier() string {
	if s.Status != "" && s.Status != "ok" {
		return "unknown"
	}
	switch strings.ToLower(strings.TrimSpace(s.Tier)) {
	case "free":
		return "free"
	case "plus":
		return "plus"
	case "pro":
		return "pro"
	case "ultra", "ultra_pro":
		return "ultra"
	default:
		return "unknown"
	}
}

// IsConfirmedFree 判断账号是否已确认属于免费档位。
func (s SubscriptionInfo) IsConfirmedFree() bool {
	return s.Source == "official" && s.RPC == "GetUserStatus" && s.Status == "ok" && s.Tier == "free"
}

// IsConfirmedDeepExcluded 判断账号是否已确认属于不支持深度推理模型的档位。
func (s SubscriptionInfo) IsConfirmedDeepExcluded() bool {
	return s.Source == "official" && s.RPC == "GetUserStatus" && s.Status == "ok" && IsDeepExcludedTier(s.Tier)
}

var tierByCode = map[int]string{
	1: "free",
	2: "pro",
	3: "ultra",
	4: "plus",
	5: "ultra_pro",
}

var tierNameByCode = map[int]string{
	0: "TIER_UNSPECIFIED",
	1: "BASIC_USER",
	2: "TIER1",
	3: "TIER2",
	4: "LITE_USER",
	5: "TIER_PRO",
}

// TermsInfo 记录服务条款的确认状态与版本号。
type TermsInfo struct {
	Status        string `json:"status"` // unknown | accepted | error
	Version       int    `json:"version,omitempty"`
	LegacyVersion int    `json:"legacy_version,omitempty"`
	AcceptedAt    string `json:"accepted_at,omitempty"`
	ErrorCode     string `json:"error_code,omitempty"`
}

// UsageRow 表示 GetUsageInfo 返回的单条额度窗口记录。
type UsageRow struct {
	Label             string   `json:"label"`
	ProviderPercent   *float64 `json:"provider_percent,omitempty"`
	RatioMode         string   `json:"ratio_mode,omitempty"`
	ProviderTimestamp string   `json:"provider_timestamp,omitempty"`
	ResetKind         string   `json:"reset_kind,omitempty"`
	GroupType         *int     `json:"group_type,omitempty"`
	SourcePath        string   `json:"source_path,omitempty"`
}

// QuotaBudget 表示从生成响应字段 20 解析出的被动额度预算项。
type QuotaBudget struct {
	SourcePath       string   `json:"source_path"`
	Available        *float64 `json:"available,omitempty"`
	Max              *float64 `json:"max,omitempty"`
	RemainingPercent *float64 `json:"remaining_percent,omitempty"`
	ProviderPercent  *int     `json:"provider_percent,omitempty"`
	Unit             *int     `json:"unit,omitempty"`
	RefillAt         string   `json:"refill_at,omitempty"`
}

// QuotaRefill 表示从生成响应字段 29/33 解析出的额度重置时间。
type QuotaRefill struct {
	SourcePath  string `json:"source_path"`
	RefillAt    string `json:"refill_at"`
	Action      *int   `json:"action,omitempty"`
	FeatureMode *int   `json:"feature_mode,omitempty"`
}

// QuotaInfo 汇总主动查询（GetUsageInfo）与响应内被动观测到的额度数据。
type QuotaInfo struct {
	Source           string        `json:"source"`
	Provider         string        `json:"provider"`
	Status           string        `json:"status"` // unqueried | ok | missing | error
	UpdatedAt        string        `json:"updated_at,omitempty"`
	LastAttemptAt    string        `json:"last_attempt_at,omitempty"`
	ErrorCode        string        `json:"error_code,omitempty"`
	RemainingPercent *float64      `json:"remaining_percent,omitempty"`
	Budgets          []QuotaBudget `json:"budgets,omitempty"`
	Refills          []QuotaRefill `json:"refills,omitempty"`
	UsageRows        []UsageRow    `json:"usage_rows,omitempty"`
}

// RobinRPCClient 封装针对 RobinService 的一元 HTTP/2 gRPC 调用（状态、额度、条款、删会话）。
type RobinRPCClient struct {
	HTTPClient *http.Client
	Origin     string
}

func (c *RobinRPCClient) origin() string {
	if c.Origin != "" {
		return strings.TrimRight(c.Origin, "/")
	}
	return wire.RobinOrigin
}

func (c *RobinRPCClient) unaryRPC(ctx context.Context, accessToken, rpcPath string, payload []byte, timeout time.Duration) ([]byte, int, int, error) {
	if accessToken == "" || strings.ContainsAny(accessToken, " \t\r\n") {
		return nil, 0, -1, flowErr("ROBIN_OAUTH_CODE_MISSING", "missing access token", http.StatusUnauthorized)
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	framed, err := wire.FrameGRPC(payload)
	if err != nil {
		return nil, 0, -1, err
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.origin()+rpcPath, bytes.NewReader(framed))
	if err != nil {
		return nil, 0, -1, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("TE", "trailers")
	req.Header.Set("Grpc-Timeout", fmt.Sprintf("%dm", timeout.Milliseconds()))
	req.Header.Set("User-Agent", wire.UserAgent)

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, 0, -1, flowErr("ROBIN_RPC_DIAL_FAIL", err.Error(), http.StatusBadGateway)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return nil, resp.StatusCode, -1, flowErr("ROBIN_RPC_STREAM_ERR", err.Error(), http.StatusBadGateway)
	}

	grpcStatus := -1
	rawGS := resp.Trailer.Get("Grpc-Status")
	if rawGS == "" {
		rawGS = resp.Header.Get("Grpc-Status")
	}
	if rawGS != "" {
		if parsed, err := strconv.Atoi(strings.TrimSpace(rawGS)); err == nil && parsed >= 0 && parsed <= 16 {
			grpcStatus = parsed
		}
	}

	if resp.StatusCode == http.StatusTooManyRequests || grpcStatus == 8 {
		return nil, resp.StatusCode, grpcStatus, flowErr("ROBIN_RPC_THROTTLED", "rate limited", http.StatusTooManyRequests)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || grpcStatus == 7 || grpcStatus == 16 {
		return nil, resp.StatusCode, grpcStatus, flowErr("ROBIN_RPC_AUTH_FAIL", "auth rejected", http.StatusForbidden)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, grpcStatus, flowErr("ROBIN_RPC_HTTP_ERR", fmt.Sprintf("HTTP %d", resp.StatusCode), http.StatusBadGateway)
	}
	if grpcStatus > 0 {
		if grpcStatus == 9 {
			return nil, resp.StatusCode, grpcStatus, flowErr("ROBIN_RPC_PRECONDITION", "precondition failed", http.StatusPreconditionFailed)
		}
		return nil, resp.StatusCode, grpcStatus, flowErr("ROBIN_RPC_REJECTED", fmt.Sprintf("gRPC status %d", grpcStatus), http.StatusBadGateway)
	}

	// Check transport status separately from the unary response payload.
	// No documented business payload proves the conversation disappeared.
	if rpcPath == wire.RPCDeleteConversation {
		media, _, parseErr := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		statuses := append(resp.Header.Values("Grpc-Status"), resp.Trailer.Values("Grpc-Status")...)
		if parseErr != nil || (media != "application/grpc" && media != "application/grpc+proto") ||
			len(statuses) != 1 || statuses[0] != "0" {
			return nil, resp.StatusCode, grpcStatus, flowErr("ROBIN_RPC_BAD_BODY", "unverified delete response", http.StatusBadGateway)
		}
	}
	dec := wire.NewStreamFrameDecoder(512 * 1024)
	frames, err := dec.Feed(body)
	if err != nil {
		return nil, resp.StatusCode, grpcStatus, flowErr("ROBIN_RPC_BAD_BODY", err.Error(), http.StatusBadGateway)
	}
	if err := dec.Finish(); err != nil {
		return nil, resp.StatusCode, grpcStatus, flowErr("ROBIN_RPC_BAD_BODY", err.Error(), http.StatusBadGateway)
	}
	if rpcPath == wire.RPCDeleteConversation {
		if len(frames) != 1 {
			return nil, resp.StatusCode, grpcStatus, flowErr("ROBIN_RPC_BAD_BODY", "expected one delete response frame", http.StatusBadGateway)
		}
		// Validate the protobuf envelope only. A well-formed response does not confirm deletion.
		if _, err := wire.Parse(frames[0]); err != nil {
			return nil, resp.StatusCode, grpcStatus, flowErr("ROBIN_RPC_BAD_BODY", "invalid delete response message", http.StatusBadGateway)
		}
	}
	if len(frames) == 0 {
		return nil, resp.StatusCode, grpcStatus, nil
	}
	return frames[0], resp.StatusCode, grpcStatus, nil
}

// BuildSubscriptionRequest 构造声明能力位 529 的 GetUserStatus 请求载荷。
func BuildSubscriptionRequest() ([]byte, error) {
	ui := uint64(1)
	meta, err := wire.EncodeRequestMetadata(wire.RequestMetadata{
		ClientType:                 21,
		UISource:                   &ui,
		LanguageCode:               "en",
		InterfaceLanguageCode:      "en",
		SubscriptionTierCapability: true,
	})
	if err != nil {
		return nil, err
	}
	return wire.FieldBytes(1, meta), nil
}

// DecodeSubscriptionResponse 解析 GetUserStatusResponse 中的档位（21）与强制标记（29）。
func DecodeSubscriptionResponse(payload []byte) (SubscriptionInfo, error) {
	fields, err := wire.Parse(payload)
	if err != nil {
		return SubscriptionInfo{}, flowErr("ROBIN_TIER_DECODE_FAIL", err.Error(), http.StatusBadGateway)
	}
	tierF, err := wire.FindOne(fields, 21, wire.WireVarint)
	if err != nil {
		return SubscriptionInfo{}, flowErr("ROBIN_TIER_DECODE_FAIL", err.Error(), http.StatusBadGateway)
	}
	forcedF, err := wire.FindOne(fields, 29, wire.WireVarint)
	if err != nil {
		return SubscriptionInfo{}, flowErr("ROBIN_TIER_DECODE_FAIL", err.Error(), http.StatusBadGateway)
	}

	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	info := SubscriptionInfo{
		Source:        "official",
		Provider:      "robin-native",
		RPC:           "GetUserStatus",
		Status:        "missing",
		Tier:          "unknown",
		UpdatedAt:     nowStr,
		LastAttemptAt: nowStr,
	}
	if tierF != nil {
		v, err := wire.ScalarUint64(tierF)
		if err != nil || v > 0x7fffffff {
			return SubscriptionInfo{}, flowErr("ROBIN_TIER_DECODE_FAIL", "invalid native tier varint", http.StatusBadGateway)
		}
		ti := int(v)
		info.NativeTier = &ti
		if name, ok := tierNameByCode[ti]; ok {
			info.NativeTierName = name
		} else {
			info.NativeTierName = "UNRECOGNIZED"
		}
		if tStr, ok := tierByCode[ti]; ok {
			info.Tier = tStr
			info.Status = "ok"
		}
	}
	if forcedF != nil {
		v, err := wire.ScalarUint64(forcedF)
		if err != nil || v > 1 {
			return SubscriptionInfo{}, flowErr("ROBIN_TIER_DECODE_FAIL", "invalid isForced flag", http.StatusBadGateway)
		}
		b := v == 1
		info.IsForced = &b
	}
	return info, nil
}

// FetchSubscription 调用 GetUserStatus 探测账号订阅档位。
func (c *RobinRPCClient) FetchSubscription(ctx context.Context, accessToken string) (SubscriptionInfo, error) {
	reqBytes, err := BuildSubscriptionRequest()
	if err != nil {
		return SubscriptionInfo{}, err
	}
	frame, _, _, err := c.unaryRPC(ctx, accessToken, wire.RPCGetUserStatus, reqBytes, 10*time.Second)
	if err != nil {
		return SubscriptionInfo{
			Source:        "unknown",
			Status:        "error",
			Tier:          "unknown",
			LastAttemptAt: time.Now().UTC().Format(time.RFC3339Nano),
			ErrorCode:     errCode(err, "ROBIN_TIER_PROBE_FAIL"),
		}, err
	}
	if frame == nil {
		return SubscriptionInfo{}, flowErr("ROBIN_TIER_INCOMPLETE", "empty response", http.StatusBadGateway)
	}
	return DecodeSubscriptionResponse(frame)
}

// FetchUsageInfo 调用 GetUsageInfo 获取账号额度使用窗口。
func (c *RobinRPCClient) FetchUsageInfo(ctx context.Context, accessToken string) (QuotaInfo, error) {
	frame, _, _, err := c.unaryRPC(ctx, accessToken, wire.RPCGetUsageInfo, nil, 10*time.Second)
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	if err != nil {
		return QuotaInfo{
			Source:        "unknown",
			Provider:      "robin-native",
			Status:        "error",
			LastAttemptAt: nowStr,
			ErrorCode:     errCode(err, "ROBIN_QUOTA_PROBE_FAIL"),
		}, err
	}
	rows, err := DecodeUsageInfo(frame)
	if err != nil {
		return QuotaInfo{
			Source:        "unknown",
			Provider:      "robin-native",
			Status:        "error",
			LastAttemptAt: nowStr,
			ErrorCode:     "ROBIN_QUOTA_DECODE_FAIL",
		}, err
	}
	status := "missing"
	if len(rows) > 0 {
		status = "ok"
	}
	return QuotaInfo{
		Source:        "official",
		Provider:      "robin-native",
		Status:        status,
		UpdatedAt:     nowStr,
		LastAttemptAt: nowStr,
		UsageRows:     rows,
	}, nil
}

// DecodeUsageInfo 解析 GetUsageInfo 响应中的额度分组与行条目。
func DecodeUsageInfo(payload []byte) ([]UsageRow, error) {
	if len(payload) == 0 {
		return nil, nil
	}
	root, err := wire.Parse(payload)
	if err != nil {
		return nil, err
	}
	groups := wire.FindAll(root, 3)
	if len(groups) > 16 {
		return nil, errors.New("quota: too many usage groups")
	}
	var out []UsageRow
	for gi, grp := range groups {
		if grp.Wire != wire.WireBytes {
			return nil, errors.New("quota: invalid usage group wire type")
		}
		gf, err := wire.Parse(grp.Payload)
		if err != nil {
			return nil, err
		}
		var groupType *int
		if gtf, err := wire.FindOne(gf, 1, wire.WireVarint); err == nil && gtf != nil {
			if v, err := wire.ScalarUint64(gtf); err == nil && v <= 0x7fffffff {
				iv := int(v)
				groupType = &iv
			}
		}
		rows := wire.FindAll(gf, 2)
		if len(rows) > 32 {
			return nil, errors.New("quota: too many usage rows")
		}
		for ri, row := range rows {
			if row.Wire != wire.WireBytes {
				return nil, errors.New("quota: invalid row wire type")
			}
			rf, err := wire.Parse(row.Payload)
			if err != nil {
				return nil, err
			}
			entry := UsageRow{
				RatioMode:  "consumed_ratio",
				ResetKind:  "quota_window_reset",
				GroupType:  groupType,
				SourcePath: fmt.Sprintf("usage_rpc/group[%d]/slot[%d]", gi, ri),
			}
			if tf, err := wire.FindOne(rf, 1, wire.WireBytes); err == nil && tf != nil {
				entry.ProviderTimestamp = decodeProtoTimestamp(tf.Payload)
			}
			if pf, err := wire.FindOne(rf, 2, wire.WireFixed32); err == nil && pf != nil {
				val, err := wire.Float32Value(pf)
				if err != nil || val < 0 || val > 1 {
					return nil, errors.New("quota: invalid usage percentage float")
				}
				pct := math.Round(float64(val)*1000) / 10
				entry.ProviderPercent = &pct
			}
			if lf, err := wire.FindOne(rf, 3, wire.WireBytes); err == nil && lf != nil && utf8.Valid(lf.Payload) {
				entry.Label = string(lf.Payload)
			}
			if entry.Label != "" || entry.ProviderPercent != nil {
				out = append(out, entry)
			}
		}
	}
	return out, nil
}

// DecodePassiveQuota 从生成响应字段 20/29/33 提取被动额度与重置时间。
func DecodePassiveQuota(fields []wire.RawField) *QuotaInfo {
	var budgets []QuotaBudget
	var refills []QuotaRefill

	for _, f := range wire.FindAll(fields, 20) {
		if f.Wire != wire.WireBytes {
			continue
		}
		root, err := wire.Parse(f.Payload)
		if err != nil {
			continue
		}
		for i, r := range wire.FindAll(root, 1) {
			if r.Wire != wire.WireBytes {
				continue
			}
			bf, err := wire.Parse(r.Payload)
			if err != nil {
				continue
			}
			b := QuotaBudget{SourcePath: fmt.Sprintf("gen_reply/budget[%d]", i)}
			if uf, err := wire.FindOne(bf, 2, wire.WireVarint); err == nil && uf != nil {
				if v, err := wire.ScalarUint64(uf); err == nil && v <= 0x7fffffff {
					iv := int(v)
					b.Unit = &iv
				}
			}
			if pf, err := wire.FindOne(bf, 4, wire.WireVarint); err == nil && pf != nil {
				if v, err := wire.ScalarUint64(pf); err == nil && v <= 100 {
					iv := int(v)
					b.ProviderPercent = &iv
				}
			}
			if rf, err := wire.FindOne(bf, 5, wire.WireBytes); err == nil && rf != nil {
				b.RefillAt = decodeProtoTimestamp(rf.Payload)
			}
			if af, err := wire.FindOne(bf, 7, wire.WireFixed32); err == nil && af != nil {
				if v, err := wire.Float32Value(af); err == nil && v >= 0 {
					fv := float64(v)
					b.Available = &fv
				}
			}
			if mf, err := wire.FindOne(bf, 8, wire.WireFixed32); err == nil && mf != nil {
				if v, err := wire.Float32Value(mf); err == nil && v >= 0 {
					fv := float64(v)
					b.Max = &fv
				}
			}
			if b.Available != nil && b.Max != nil && *b.Max > 0 && *b.Available <= *b.Max {
				rp := math.Round((*b.Available / *b.Max)*1000) / 10
				b.RemainingPercent = &rp
			}
			budgets = append(budgets, b)
		}
	}

	for _, f := range wire.FindAll(fields, 29) {
		if f.Wire != wire.WireBytes {
			continue
		}
		root, err := wire.Parse(f.Payload)
		if err != nil {
			continue
		}
		for i, r := range wire.FindAll(root, 2) {
			if r.Wire != wire.WireBytes {
				continue
			}
			rf, err := wire.Parse(r.Payload)
			if err != nil {
				continue
			}
			if tf, err := wire.FindOne(rf, 1, wire.WireBytes); err == nil && tf != nil {
				if ts := decodeProtoTimestamp(tf.Payload); ts != "" {
					entry := QuotaRefill{
						SourcePath: fmt.Sprintf("gen_reply/refill_notice[%d]", i),
						RefillAt:   ts,
					}
					if af, err := wire.FindOne(rf, 2, wire.WireVarint); err == nil && af != nil {
						if v, err := wire.ScalarUint64(af); err == nil && v <= 0x7fffffff {
							iv := int(v)
							entry.Action = &iv
						}
					}
					refills = append(refills, entry)
				}
			}
		}
	}

	for _, f := range wire.FindAll(fields, 33) {
		if f.Wire != wire.WireBytes {
			continue
		}
		root, err := wire.Parse(f.Payload)
		if err != nil {
			continue
		}
		if tf, err := wire.FindOne(root, 6, wire.WireBytes); err == nil && tf != nil {
			if ts := decodeProtoTimestamp(tf.Payload); ts != "" {
				refills = append(refills, QuotaRefill{
					SourcePath: "gen_reply/window_reset",
					RefillAt:   ts,
				})
			}
		}
		for _, dis := range wire.FindAll(root, 4) {
			if dis.Wire != wire.WireBytes {
				continue
			}
			df, err := wire.Parse(dis.Payload)
			if err != nil {
				continue
			}
			if tf, err := wire.FindOne(df, 2, wire.WireBytes); err == nil && tf != nil {
				if ts := decodeProtoTimestamp(tf.Payload); ts != "" {
					entry := QuotaRefill{
						SourcePath: "gen_reply/mode_cooldown",
						RefillAt:   ts,
					}
					if mf, err := wire.FindOne(df, 1, wire.WireVarint); err == nil && mf != nil {
						if v, err := wire.ScalarUint64(mf); err == nil && v <= 0x7fffffff {
							iv := int(v)
							entry.FeatureMode = &iv
						}
					}
					refills = append(refills, entry)
				}
			}
		}
	}

	if len(budgets) == 0 && len(refills) == 0 {
		return nil
	}
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	q := &QuotaInfo{
		Source:    "official",
		Provider:  "robin-native",
		Status:    "ok",
		UpdatedAt: nowStr,
		Budgets:   budgets,
		Refills:   refills,
	}
	if len(budgets) == 1 && budgets[0].RemainingPercent != nil {
		q.RemainingPercent = budgets[0].RemainingPercent
	}
	return q
}

func decodeProtoTimestamp(data []byte) string {
	fields, err := wire.Parse(data)
	if err != nil {
		return ""
	}
	sf, err := wire.FindOne(fields, 1, wire.WireVarint)
	if err != nil || sf == nil {
		return ""
	}
	secs, err := wire.ScalarUint64(sf)
	if err != nil || secs > 253402300799 {
		return ""
	}
	var nanos uint64
	if nf, err := wire.FindOne(fields, 2, wire.WireVarint); err == nil && nf != nil {
		nanos, _ = wire.ScalarUint64(nf)
		if nanos > 999999999 {
			return ""
		}
	}
	return time.Unix(int64(secs), int64(nanos)).UTC().Format(time.RFC3339Nano)
}

// AcceptMainTerms 查询最新主服务条款版本并提交确认。
func (c *RobinRPCClient) AcceptMainTerms(ctx context.Context, accessToken, lang string) (TermsInfo, error) {
	if lang == "" {
		lang = "en"
	}
	ui := uint64(1)
	meta, err := wire.EncodeRequestMetadata(wire.RequestMetadata{
		ClientType:            21,
		UISource:              &ui,
		LanguageCode:          lang,
		InterfaceLanguageCode: lang,
	})
	if err != nil {
		return TermsInfo{}, err
	}

	verReq := wire.Concat(wire.FieldString(1, lang), wire.FieldBytes(2, meta))
	verFrame, _, _, err := c.unaryRPC(ctx, accessToken, wire.RPCGetTermsVersion, verReq, 10*time.Second)
	if err != nil {
		return TermsInfo{Status: "error", ErrorCode: errCode(err, "ROBIN_TERMS_ACCEPT_FAIL")}, err
	}
	vfs, err := wire.Parse(verFrame)
	if err != nil {
		return TermsInfo{Status: "error", ErrorCode: "ROBIN_TERMS_BAD_REPLY"}, err
	}
	var verNo, legacyVer int
	if f1, err := wire.FindOne(vfs, 1, wire.WireVarint); err == nil && f1 != nil {
		if v, err := wire.ScalarUint64(f1); err == nil {
			verNo = int(v)
		}
	}
	if f2, err := wire.FindOne(vfs, 2, wire.WireVarint); err == nil && f2 != nil {
		if v, err := wire.ScalarUint64(f2); err == nil {
			legacyVer = int(v)
		}
	}
	targetVer := legacyVer
	if targetVer <= 0 {
		targetVer = verNo
	}
	if targetVer <= 0 {
		return TermsInfo{Status: "error", ErrorCode: "ROBIN_TERMS_NO_VERSION"}, flowErr("ROBIN_TERMS_NO_VERSION", "missing terms version", http.StatusBadGateway)
	}
	_ = hex.EncodeToString(sha256Sum(verFrame))

	now := time.Now().UTC()
	tsParts := [][]byte{wire.FieldVarint(1, uint64(now.Unix()))}
	if now.Nanosecond() > 0 {
		tsParts = append(tsParts, wire.FieldVarint(2, uint64(now.Nanosecond())))
	}
	acceptBody := wire.Concat(
		wire.FieldString(4, wire.UserAgent),
		wire.FieldVarint(5, 21),
		wire.FieldVarint(6, uint64(targetVer)),
		wire.FieldBytes(7, meta),
		wire.FieldBytes(10, wire.Concat(tsParts...)),
	)
	if _, _, _, err := c.unaryRPC(ctx, accessToken, wire.RPCAcceptTerms, acceptBody, 10*time.Second); err != nil {
		return TermsInfo{Status: "error", ErrorCode: errCode(err, "ROBIN_TERMS_ACCEPT_FAIL")}, err
	}
	return TermsInfo{
		Status:        "accepted",
		Version:       targetVer,
		LegacyVersion: targetVer,
		AcceptedAt:    now.Format(time.RFC3339Nano),
	}, nil
}

// DeleteConversation 发送带超时的 DeleteConversation 请求以清理临时会话。
func (c *RobinRPCClient) DeleteConversation(ctx context.Context, accessToken, conversationID string) error {
	reqBytes, err := wire.BuildDeleteConversationRequest(conversationID)
	if err != nil {
		return err
	}
	_, _, _, err = c.unaryRPC(ctx, accessToken, wire.RPCDeleteConversation, reqBytes, 5*time.Second)
	return err
}

func errCode(err error, fallback string) string {
	var fe *FlowError
	if errors.As(err, &fe) && fe.Code != "" {
		return fe.Code
	}
	return fallback
}

func sha256Sum(b []byte) []byte {
	s := sha256.Sum256(b)
	return s[:]
}
