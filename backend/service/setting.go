package service

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"x-ui/backend/model"
)

const (
	subscriptionNameKey = "subscription_name"
	subPathKey          = "sub_path"
	// 用过的前缀，旧地址要明确 404，不能被前端页面兜底成 200
	subPathHistoryKey = "sub_path_history"
	// DefaultSubPath 是没有自定义时的订阅地址前缀
	DefaultSubPath = "api/sub"
	jwtSecretKey   = "jwt_secret"
	timezoneKey    = "timezone"
	// 面板 HTTPS 使用的证书 ID，没有这一行表示不启用
	webCertificateKey = "web_certificate_id"

	defaultTimezone = "UTC"
	timezoneMaxLen  = 64
)

var (
	ErrSubscriptionNameInvalid = errors.New("订阅名称最多 128 个字符，不能包含控制字符、斜杠或反斜杠")
	ErrSettingInvalid          = errors.New("时区应为 IANA 时区名称，如 Asia/Shanghai")
	ErrSettingCertificate      = errors.New("证书不存在或还没有签发")
	ErrSubPathInvalid          = errors.New("订阅地址前缀格式不正确或与面板路径冲突")
)

type SubscriptionName string

func (n SubscriptionName) normalize() (string, error) {
	name := strings.TrimSpace(string(n))
	if utf8.RuneCountInString(name) > 128 || strings.ContainsAny(string(n), "/\\\u2028\u2029") || strings.IndexFunc(string(n), unicode.IsControl) >= 0 {
		return "", ErrSubscriptionNameInvalid
	}
	return name, nil
}

// SubPath 是订阅地址前缀，如 api/sub、my/sub、ceshi，后面接用户令牌
type SubPath string

// 与面板已有路径冲突的前缀：首段为前端页面/静态资源，或 api 下已占用的接口段
var (
	reservedFirstSegment = map[string]bool{
		"assets": true, "login": true, "plans": true, "users": true, "nodes": true,
		"groups": true, "certificates": true, "dns-accounts": true, "settings": true,
	}
	reservedAPISecondSegment = map[string]bool{
		"login": true, "me": true, "settings": true, "nodes": true, "cores": true,
		"groups": true, "plans": true, "subscription-templates": true, "users": true,
		"inbounds": true, "dns": true, "certificates": true, "proxy": true, "server": true,
	}
)

func (p SubPath) normalize() (string, error) {
	path := strings.TrimSpace(string(p))
	segments := strings.Split(path, "/")
	if len(path) == 0 || len(path) > 64 || len(segments) > 4 {
		return "", ErrSubPathInvalid
	}
	for _, seg := range segments {
		if len(seg) == 0 || len(seg) > 32 {
			return "", ErrSubPathInvalid
		}
		for _, r := range seg {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
				return "", ErrSubPathInvalid
			}
		}
	}
	if reservedFirstSegment[segments[0]] {
		return "", ErrSubPathInvalid
	}
	if segments[0] == "api" && (len(segments) < 2 || reservedAPISecondSegment[segments[1]]) {
		return "", ErrSubPathInvalid
	}
	return path, nil
}

// Settings 是管理员可以修改的设置，不含 JWT 密钥
type Settings struct {
	Timezone string `json:"timezone"`
	// 面板 HTTPS 使用的证书，0 表示不启用
	CertificateID    uint    `json:"certificate_id"`
	SubscriptionName *string `json:"subscription_name"`
	// 订阅地址前缀，nil 表示不修改
	SubPath *string `json:"sub_path"`
}

// load 从数据库读取，没有保存过的项取默认值
func (s *Settings) load(tx *gorm.DB) error {
	var rows []model.Setting
	keys := clause.IN{Column: clause.Column{Name: "key"}, Values: []any{timezoneKey, webCertificateKey, subscriptionNameKey, subPathKey}}
	if err := tx.Where(keys).Find(&rows).Error; err != nil {
		return err
	}
	defaultSubPath := DefaultSubPath
	*s = Settings{Timezone: defaultTimezone, SubscriptionName: new(string), SubPath: &defaultSubPath}
	for _, row := range rows {
		switch row.Key {
		case subscriptionNameKey:
			s.SubscriptionName = &row.Value
		case subPathKey:
			if v, err := SubPath(row.Value).normalize(); err == nil {
				s.SubPath = &v
			}
		case timezoneKey:
			s.Timezone = row.Value
		case webCertificateKey:
			id, err := strconv.ParseUint(row.Value, 10, 0)
			if err != nil {
				return err
			}
			s.CertificateID = uint(id)
		}
	}
	return nil
}

// saveCertificate 保存 HTTPS 证书的选择，只接受已经签发的证书
func (s *Settings) saveCertificate(tx *gorm.DB) error {
	row := model.Setting{Key: webCertificateKey}
	if s.CertificateID == 0 {
		return tx.Delete(&row).Error
	}
	var count int64
	if err := tx.Model(&model.Certificate{}).Where("id = ? AND cert_pem <> ?", s.CertificateID, "").Count(&count).Error; err != nil {
		return err
	}
	if count == 0 {
		return ErrSettingCertificate
	}
	row.Value = strconv.FormatUint(uint64(s.CertificateID), 10)
	return tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error
}

func (s *Settings) location() (*time.Location, error) {
	// LoadLocation 把空串当作 UTC、把 Local 当作服务器时区，都不是明确的时区名称
	if s.Timezone == "" || s.Timezone == "Local" || len(s.Timezone) > timezoneMaxLen {
		return nil, ErrSettingInvalid
	}
	loc, err := time.LoadLocation(s.Timezone)
	if err != nil {
		return nil, ErrSettingInvalid
	}
	return loc, nil
}

type SettingService struct {
	db   *gorm.DB
	cert *WebCertificate
	now  func() time.Time

	// 订阅前缀缓存，修改设置后更新，路由按它动态匹配
	mu          sync.RWMutex
	loaded      bool
	subPath     string
	oldSubPaths []string
}

// SubPath 返回当前订阅地址前缀，第一次调用时从数据库读取
func (s *SettingService) SubPath() string {
	s.mu.RLock()
	cached, loaded := s.subPath, s.loaded
	s.mu.RUnlock()
	if loaded {
		return cached
	}
	settings, err := s.Get()
	path := DefaultSubPath
	if err == nil && settings.SubPath != nil {
		path = *settings.SubPath
	}
	var history model.Setting
	olds := []string{}
	if err := s.db.Where(&model.Setting{Key: subPathHistoryKey}).First(&history).Error; err == nil && history.Value != "" {
		olds = strings.Split(history.Value, "\n")
	}
	s.mu.Lock()
	if !s.loaded {
		s.subPath, s.oldSubPaths, s.loaded = path, olds, true
	}
	path = s.subPath
	s.mu.Unlock()
	return path
}

// IsOldSubPath 判断路径是否命中用过的前缀（旧订阅地址）
func (s *SettingService) IsOldSubPath(urlPath string) bool {
	current := s.SubPath()
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, old := range s.oldSubPaths {
		if old == current {
			continue
		}
		if token, ok := strings.CutPrefix(urlPath, "/"+old+"/"); ok && token != "" && !strings.Contains(token, "/") {
			return true
		}
	}
	return false
}

func NewSettingService(db *gorm.DB, cert *WebCertificate, now func() time.Time) *SettingService {
	return &SettingService{db: db, cert: cert, now: now}
}

func (s *SettingService) Get() (Settings, error) {
	var settings Settings
	err := settings.load(s.db)
	return settings, err
}

// Update 保存设置；时区变化时重新计算所有用户下次清零流量的时间
func (s *SettingService) Update(in Settings) (Settings, error) {
	loc, err := in.location()
	if err != nil {
		return Settings{}, err
	}
	if in.SubPath != nil {
		path, err := SubPath(*in.SubPath).normalize()
		if err != nil {
			return Settings{}, err
		}
		in.SubPath = &path
	}
	if in.SubscriptionName != nil {
		name, err := SubscriptionName(*in.SubscriptionName).normalize()
		if err != nil {
			return Settings{}, err
		}
		in.SubscriptionName = &name
	}
	finalSubPath := ""
	previousSubPath := ""
	err = s.db.Transaction(func(tx *gorm.DB) error {
		var old Settings
		if err := old.load(tx); err != nil {
			return err
		}
		if old.CertificateID != in.CertificateID {
			if err := in.saveCertificate(tx); err != nil {
				return err
			}
		}
		if in.SubscriptionName == nil {
			in.SubscriptionName = old.SubscriptionName
		} else if *in.SubscriptionName != *old.SubscriptionName {
			row := model.Setting{Key: subscriptionNameKey, Value: *in.SubscriptionName}
			if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error; err != nil {
				return err
			}
		}
		if in.SubPath == nil {
			in.SubPath = old.SubPath
		} else if *in.SubPath != *old.SubPath {
			previousSubPath = *old.SubPath
			row := model.Setting{Key: subPathKey, Value: *in.SubPath}
			if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error; err != nil {
				return err
			}
			var history model.Setting
			olds := []string{}
			if err := tx.Where(&model.Setting{Key: subPathHistoryKey}).First(&history).Error; err == nil && history.Value != "" {
				olds = strings.Split(history.Value, "\n")
			}
			olds = append(olds, previousSubPath)
			if len(olds) > 20 {
				olds = olds[len(olds)-20:]
			}
			history = model.Setting{Key: subPathHistoryKey, Value: strings.Join(olds, "\n")}
			if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&history).Error; err != nil {
				return err
			}
		}
		finalSubPath = *in.SubPath
		if old.Timezone == in.Timezone {
			return nil
		}
		row := model.Setting{Key: timezoneKey, Value: in.Timezone}
		if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error; err != nil {
			return err
		}
		var plans []model.Plan
		if err := tx.Where("traffic_reset <> ?", model.ResetNever).Find(&plans).Error; err != nil {
			return err
		}
		schedule := trafficSchedule{now: s.now(), loc: loc}
		for i := range plans {
			if err := schedule.replan(tx, &plans[i]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Settings{}, err
	}
	s.cert.Invalidate()
	s.mu.Lock()
	s.subPath = finalSubPath
	if previousSubPath != "" && s.loaded {
		s.oldSubPaths = append(s.oldSubPaths, previousSubPath)
		if len(s.oldSubPaths) > 20 {
			s.oldSubPaths = s.oldSubPaths[len(s.oldSubPaths)-20:]
		}
	}
	s.mu.Unlock()
	return in, nil
}

// DisableHTTPS 关闭面板的 HTTPS，正在运行的面板在 webCertificateTTL 内生效
func (s *SettingService) DisableHTTPS() error {
	return (&Settings{}).saveCertificate(s.db)
}

// JWTSecret 返回 JWT 的签名密钥：库里没有时写入一个随机值，已有则保留原值
func (s *SettingService) JWTSecret() ([]byte, error) {
	secret := make([]byte, 32)
	rand.Read(secret)
	setting := model.Setting{Key: jwtSecretKey, Value: base64.StdEncoding.EncodeToString(secret)}
	if err := s.db.Clauses(clause.OnConflict{DoNothing: true}).Create(&setting).Error; err != nil {
		return nil, err
	}
	if err := s.db.Where(&model.Setting{Key: jwtSecretKey}).First(&setting).Error; err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(setting.Value)
}
