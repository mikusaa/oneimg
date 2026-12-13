package services

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"unicode/utf8"

	"oneimg/backend/database"
	"oneimg/backend/models"

	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

var (
	ErrUsernameInvalid  = errors.New("username must contain between 3 and 50 characters")
	ErrPasswordInvalid  = errors.New("password must contain between 6 and 72 bytes")
	ErrUserRoleInvalid  = errors.New("invalid user role")
	ErrProtectedUser    = errors.New("protected user cannot be modified")
	ErrUsernameConflict = errors.New("username already exists")
	ErrBucketNotFound   = errors.New("storage bucket does not exist")
)

type UserService struct {
	db      *gorm.DB
	avatars *AvatarService
}

type UserListQuery struct {
	Page, PageSize int
	Username       string
	Role           *int
	ID             *int
	Sort, Order    string
}

type UserRecord struct {
	User         models.User
	PasskeyCount int64
}

func NewUserService(db *gorm.DB) *UserService { return &UserService{db: db} }

func (s *UserService) WithContext(ctx context.Context) *UserService {
	if s == nil {
		return nil
	}
	cp := *s
	cp.db = s.db.WithContext(ctx)
	cp.avatars = s.avatars.WithContext(ctx)
	return &cp
}

func (s *UserService) List(input UserListQuery) ([]UserRecord, int64, error) {
	query := s.db.Model(&models.User{})
	if input.ID != nil {
		query = query.Where("id = ?", *input.ID)
	}
	if strings.TrimSpace(input.Username) != "" {
		query = query.Where(database.SearchLike(s.db, "username_search"), "%"+models.SearchKey(strings.TrimSpace(input.Username))+"%")
	}
	if input.Role != nil {
		query = query.Where("role = ?", *input.Role)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var users []models.User
	orderFields := map[string]string{"id": "id", "username": database.BinaryOrder(s.db, "username"), "created_at": "created_at"}
	if err := query.Order(orderFields[input.Sort] + " " + input.Order).Offset((input.Page - 1) * input.PageSize).Limit(input.PageSize).Find(&users).Error; err != nil {
		return nil, 0, err
	}
	ids := make([]int, 0, len(users))
	for _, user := range users {
		ids = append(ids, user.ID)
	}
	type row struct {
		UserID int
		Count  int64
	}
	var rows []row
	if len(ids) > 0 {
		if err := s.db.Model(&models.PasskeyCredential{}).Select("user_id, COUNT(*) count").Where("user_id IN ?", ids).Group("user_id").Scan(&rows).Error; err != nil {
			return nil, 0, err
		}
	}
	counts := make(map[int]int64, len(rows))
	for _, item := range rows {
		counts[item.UserID] = item.Count
	}
	result := make([]UserRecord, 0, len(users))
	for _, user := range users {
		result = append(result, UserRecord{User: user, PasskeyCount: counts[user.ID]})
	}
	return result, total, nil
}

func validateAccount(username, password string, role int) (string, error) {
	username = strings.TrimSpace(username)
	if utf8.RuneCountInString(username) < 3 || utf8.RuneCountInString(username) > 50 {
		return "", ErrUsernameInvalid
	}
	if len(password) < 6 || len(password) > 72 {
		return "", ErrPasswordInvalid
	}
	if role != models.RoleAdmin && role != models.RoleUser {
		return "", ErrUserRoleInvalid
	}
	return username, nil
}

func actorHasPermission(actor models.User, code string) bool {
	if actor.ID == models.SuperAdminID {
		return true
	}
	return actor.Role == models.RoleAdmin && actor.Permission.HasPermission(code)
}

func effectiveAdminCodes(user models.User) []string {
	if user.Role != models.RoleAdmin {
		return nil
	}
	for _, code := range user.Permission.Codes {
		if code == "*" {
			return models.AllPermissionCodes()
		}
	}
	return models.FilterPermissionCodes(user.Permission.Codes)
}

func actorCanManageTarget(actor, target models.User) bool {
	if actor.ID == models.SuperAdminID {
		return true
	}
	if actor.Role != models.RoleAdmin {
		return false
	}
	for _, code := range effectiveAdminCodes(target) {
		if !actorHasPermission(actor, code) {
			return false
		}
	}
	return true
}

func (s *UserService) Create(actor models.User, username, password string, role int) (models.User, error) {
	if actor.ID != models.SuperAdminID && actor.Role != models.RoleAdmin {
		return models.User{}, ErrPermissionDenied
	}
	if role == models.RoleAdmin && !actorHasPermission(actor, "user:role:update") {
		return models.User{}, ErrPermissionDenied
	}
	username, err := validateAccount(username, password, role)
	if err != nil {
		return models.User{}, err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return models.User{}, err
	}
	user := models.User{Username: username, Password: string(hash), Role: role, Permission: models.Permission{Codes: []string{}, Buckets: []int{}}}
	if err := s.db.Create(&user).Error; err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) {
			return models.User{}, ErrUsernameConflict
		}
		return models.User{}, err
	}
	return user, nil
}

func (s *UserService) Update(actor models.User, id int, username *string, role *int) (models.User, error) {
	if id == models.SuperAdminID || id == actor.ID {
		return models.User{}, ErrProtectedUser
	}
	var user models.User
	if err := s.db.First(&user, id).Error; err != nil {
		return models.User{}, err
	}
	if !actorCanManageTarget(actor, user) {
		return models.User{}, ErrPermissionDenied
	}
	updates := map[string]any{}
	if username != nil {
		name := strings.TrimSpace(*username)
		if utf8.RuneCountInString(name) < 3 || utf8.RuneCountInString(name) > 50 {
			return models.User{}, ErrUsernameInvalid
		}
		updates["username"] = name
		updates["username_search"] = models.SearchKey(name)
	}
	if role != nil {
		if *role != models.RoleAdmin && *role != models.RoleUser {
			return models.User{}, ErrUserRoleInvalid
		}
		updates["role"] = *role
		if *role == models.RoleUser {
			user.Permission.Codes = []string{}
			updates["permission"] = user.Permission
		}
	}
	if len(updates) == 0 {
		return models.User{}, errors.New("no user fields supplied")
	}
	if err := s.db.Model(&user).Updates(updates).Error; err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) {
			return models.User{}, ErrUsernameConflict
		}
		return models.User{}, err
	}
	if err := s.db.First(&user, id).Error; err != nil {
		return models.User{}, err
	}
	return user, nil
}

func (s *UserService) Delete(actor models.User, id int) error {
	if id == models.SuperAdminID || id == actor.ID {
		return ErrProtectedUser
	}
	if s.avatars != nil {
		s.avatars.mu.Lock()
		defer s.avatars.mu.Unlock()
	}
	var user models.User
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.First(&user, id).Error; err != nil {
			return err
		}
		if !actorCanManageTarget(actor, user) {
			return ErrPermissionDenied
		}
		if err := tx.Where("user_id = ?", id).Delete(&models.PasskeyCredential{}).Error; err != nil {
			return err
		}
		if err := tx.Where("user_id = ?", id).Delete(&models.PersonalAccessToken{}).Error; err != nil {
			return err
		}
		return tx.Delete(&user).Error
	}); err != nil {
		return err
	}
	// 头像文件只在数据库删除提交后清理，失败只记录日志，不回滚已删除的用户。
	if s.avatars != nil && user.Avatar != nil {
		s.avatars.removeFile(*user.Avatar)
	}
	return nil
}

func (s *UserService) SetPermissions(actor models.User, id int, permission models.Permission) (models.User, error) {
	if id == models.SuperAdminID || id == actor.ID {
		return models.User{}, ErrProtectedUser
	}
	if err := models.ValidatePermissionCodes(permission.Codes); err != nil {
		return models.User{}, err
	}
	permission.Codes = models.FilterPermissionCodes(permission.Codes)
	for _, code := range permission.Codes {
		if !actorHasPermission(actor, code) {
			return models.User{}, ErrPermissionDenied
		}
	}
	permission.Buckets = uniqueInts(permission.Buckets)
	var user models.User
	if err := s.db.First(&user, id).Error; err != nil {
		return models.User{}, err
	}
	if !actorCanManageTarget(actor, user) {
		return models.User{}, ErrPermissionDenied
	}
	if len(permission.Buckets) > 0 {
		var count int64
		if err := s.db.Model(&models.Buckets{}).Where("id IN ?", permission.Buckets).Count(&count).Error; err != nil {
			return models.User{}, err
		}
		if count != int64(len(permission.Buckets)) {
			return models.User{}, ErrBucketNotFound
		}
	}
	if user.Role != models.RoleAdmin {
		permission.Codes = []string{}
	}
	if err := s.db.Model(&user).Update("permission", permission).Error; err != nil {
		return models.User{}, err
	}
	user.Permission = permission
	return user, nil
}

func (s *UserService) ResetPassword(actor models.User, id int) (string, error) {
	if id == models.SuperAdminID || id == actor.ID {
		return "", ErrProtectedUser
	}
	var user models.User
	if err := s.db.First(&user, id).Error; err != nil {
		return "", err
	}
	if !actorCanManageTarget(actor, user) {
		return "", ErrPermissionDenied
	}
	plain, err := randomAlphaNumeric(16)
	if err != nil {
		return "", err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(plain), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		var current models.User
		if err := tx.First(&current, id).Error; err != nil {
			return err
		}
		if !actorCanManageTarget(actor, current) {
			return ErrPermissionDenied
		}
		return rotatePassword(tx, &current, string(hash), map[string]any{})
	}); err != nil {
		return "", err
	}
	return plain, nil
}

func (s *UserService) RevokePasskeys(actor models.User, id int) error {
	if id == models.SuperAdminID || id == actor.ID {
		return ErrProtectedUser
	}
	var user models.User
	if err := s.db.First(&user, id).Error; err != nil {
		return err
	}
	if !actorCanManageTarget(actor, user) {
		return ErrPermissionDenied
	}
	return s.db.Where("user_id = ?", id).Delete(&models.PasskeyCredential{}).Error
}

func randomAlphaNumeric(length int) (string, error) {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789"
	bytes := make([]byte, length)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	for i := range bytes {
		bytes[i] = alphabet[int(bytes[i])%len(alphabet)]
	}
	return string(bytes), nil
}
