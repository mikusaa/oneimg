package services

import (
	"errors"
	"strings"
	"testing"

	"oneimg/backend/models"
)

func createServiceAdminWithCodes(t *testing.T, dbUser *UserService, username string, codes []string) models.User {
	t.Helper()
	user := models.User{
		Username:   username,
		Password:   "unused-hash",
		Role:       models.RoleAdmin,
		Permission: models.Permission{Codes: codes, Buckets: []int{}},
	}
	if err := dbUser.db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	return user
}

func TestUserManagementPermissionHierarchy(t *testing.T) {
	db := newServiceTestDB(t)
	service := NewUserService(db)

	superAdmin := createServiceAdminWithCodes(t, service, "superadmin", []string{})
	if superAdmin.ID != models.SuperAdminID {
		t.Fatalf("superAdmin.ID = %d, want %d", superAdmin.ID, models.SuperAdminID)
	}

	limitedActor := createServiceAdminWithCodes(t, service, "limited-actor", []string{
		"user:create",
		"user:delete",
		"user:role:update",
		"user:permission:update",
		"user:password:reset",
		"user:passkey:reset",
		"tag:create",
	})
	createOnlyActor := createServiceAdminWithCodes(t, service, "create-only", []string{"user:create"})
	regularUser := createServiceTestUser(t, db, "regular-user", "password123", models.RoleUser)
	higherAdmin := createServiceAdminWithCodes(t, service, "higher-admin", []string{"tag:create", "storage:delete"})
	wildcardAdmin := createServiceAdminWithCodes(t, service, "wildcard-admin", []string{"*"})
	subsetAdmin := createServiceAdminWithCodes(t, service, "subset-admin", []string{"tag:create"})

	if err := db.Create(&models.PasskeyCredential{
		UserID: higherAdmin.ID, Name: "pk-high", CredentialID: "cred-high", CredentialData: "enc",
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.PasskeyCredential{
		UserID: subsetAdmin.ID, Name: "pk-sub", CredentialID: "cred-sub", CredentialData: "enc",
	}).Error; err != nil {
		t.Fatal(err)
	}

	// 1. Create role=Admin requires SuperAdmin or user:role:update.
	if _, err := service.Create(createOnlyActor, "escalated-admin", "password123", models.RoleAdmin); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("Create(admin without user:role:update) err = %v, want ErrPermissionDenied", err)
	}
	if _, err := service.Create(regularUser, "user-by-regular", "password123", models.RoleUser); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("Create(by RoleUser) err = %v, want ErrPermissionDenied", err)
	}
	if created, err := service.Create(createOnlyActor, "normal-by-creator", "password123", models.RoleUser); err != nil || created.Role != models.RoleUser {
		t.Fatalf("Create(RoleUser with user:create) = (%+v, %v)", created, err)
	}
	if created, err := service.Create(limitedActor, "admin-by-role-updater", "password123", models.RoleAdmin); err != nil || created.Role != models.RoleAdmin {
		t.Fatalf("Create(RoleAdmin with user:role:update) = (%+v, %v)", created, err)
	}
	if created, err := service.Create(superAdmin, "admin-by-super", "password123", models.RoleAdmin); err != nil || created.Role != models.RoleAdmin {
		t.Fatalf("Create(RoleAdmin by superadmin) = (%+v, %v)", created, err)
	}

	// 2. Non-superadmin cannot operate on higherAdmin or wildcardAdmin.
	newName := "hijacked-name"
	demoteRole := models.RoleUser
	for _, target := range []models.User{higherAdmin, wildcardAdmin} {
		if _, err := service.Update(limitedActor, target.ID, &newName, nil); !errors.Is(err, ErrPermissionDenied) {
			t.Fatalf("Update username on %s err = %v, want ErrPermissionDenied", target.Username, err)
		}
		if _, err := service.Update(limitedActor, target.ID, nil, &demoteRole); !errors.Is(err, ErrPermissionDenied) {
			t.Fatalf("Update role on %s err = %v, want ErrPermissionDenied", target.Username, err)
		}
		if err := service.Delete(limitedActor, target.ID); !errors.Is(err, ErrPermissionDenied) {
			t.Fatalf("Delete on %s err = %v, want ErrPermissionDenied", target.Username, err)
		}
		if _, err := service.SetPermissions(limitedActor, target.ID, models.Permission{Codes: []string{"tag:create"}}); !errors.Is(err, ErrPermissionDenied) {
			t.Fatalf("SetPermissions on %s err = %v, want ErrPermissionDenied", target.Username, err)
		}
		if _, err := service.ResetPassword(limitedActor, target.ID); !errors.Is(err, ErrPermissionDenied) {
			t.Fatalf("ResetPassword on %s err = %v, want ErrPermissionDenied", target.Username, err)
		}
		if err := service.RevokePasskeys(limitedActor, target.ID); !errors.Is(err, ErrPermissionDenied) {
			t.Fatalf("RevokePasskeys on %s err = %v, want ErrPermissionDenied", target.Username, err)
		}
	}
	var higherPasskeys int64
	db.Model(&models.PasskeyCredential{}).Where("user_id = ?", higherAdmin.ID).Count(&higherPasskeys)
	if higherPasskeys != 1 {
		t.Fatalf("higherAdmin passkeys = %d, want 1", higherPasskeys)
	}

	// 3. SetPermissions cannot grant codes the actor does not hold.
	if _, err := service.SetPermissions(limitedActor, subsetAdmin.ID, models.Permission{Codes: []string{"tag:create", "storage:delete"}}); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("SetPermissions granting unheld code err = %v, want ErrPermissionDenied", err)
	}
	if _, err := service.SetPermissions(limitedActor, regularUser.ID, models.Permission{Codes: []string{"storage:delete"}}); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("SetPermissions granting unheld code to RoleUser err = %v, want ErrPermissionDenied", err)
	}

	// 4. Protected targets (SuperAdmin and self) remain ErrProtectedUser.
	for _, protectedID := range []int{superAdmin.ID, limitedActor.ID} {
		if _, err := service.Update(limitedActor, protectedID, &newName, nil); !errors.Is(err, ErrProtectedUser) {
			t.Fatalf("Update protected %d err = %v, want ErrProtectedUser", protectedID, err)
		}
		if err := service.Delete(limitedActor, protectedID); !errors.Is(err, ErrProtectedUser) {
			t.Fatalf("Delete protected %d err = %v, want ErrProtectedUser", protectedID, err)
		}
		if _, err := service.SetPermissions(limitedActor, protectedID, models.Permission{}); !errors.Is(err, ErrProtectedUser) {
			t.Fatalf("SetPermissions protected %d err = %v, want ErrProtectedUser", protectedID, err)
		}
		if _, err := service.ResetPassword(limitedActor, protectedID); !errors.Is(err, ErrProtectedUser) {
			t.Fatalf("ResetPassword protected %d err = %v, want ErrProtectedUser", protectedID, err)
		}
		if err := service.RevokePasskeys(limitedActor, protectedID); !errors.Is(err, ErrProtectedUser) {
			t.Fatalf("RevokePasskeys protected %d err = %v, want ErrProtectedUser", protectedID, err)
		}
	}

	// 5. Valid subset management succeeds.
	if updated, err := service.SetPermissions(limitedActor, subsetAdmin.ID, models.Permission{Codes: []string{"tag:create", "user:create"}}); err != nil || len(updated.Permission.Codes) != 2 {
		t.Fatalf("SetPermissions subset = (%+v, %v)", updated, err)
	}
	renamed := "subset-renamed"
	if updated, err := service.Update(limitedActor, subsetAdmin.ID, &renamed, nil); err != nil || updated.Username != renamed {
		t.Fatalf("Update subset = (%+v, %v)", updated, err)
	}
	if _, err := service.ResetPassword(limitedActor, subsetAdmin.ID); err != nil {
		t.Fatalf("ResetPassword subset err = %v", err)
	}
	if err := service.RevokePasskeys(limitedActor, subsetAdmin.ID); err != nil {
		t.Fatalf("RevokePasskeys subset err = %v", err)
	}
	if err := service.Delete(limitedActor, subsetAdmin.ID); err != nil {
		t.Fatalf("Delete subset err = %v", err)
	}

	// 6. SuperAdmin can manage higherAdmin without holding explicit codes.
	if _, err := service.SetPermissions(superAdmin, higherAdmin.ID, models.Permission{Codes: []string{"setting:security"}}); err != nil {
		t.Fatalf("SuperAdmin SetPermissions err = %v", err)
	}
	if err := service.Delete(superAdmin, higherAdmin.ID); err != nil {
		t.Fatalf("SuperAdmin Delete err = %v", err)
	}
}

func TestPasswordByteLimit72(t *testing.T) {
	db := newServiceTestDB(t)
	if err := db.Create(&models.Settings{StartRegister: true}).Error; err != nil {
		t.Fatal(err)
	}
	users := NewUserService(db)
	accounts := NewAccountService(db)
	superAdmin := createServiceAdminWithCodes(t, users, "superadmin-pwd", []string{})

	pass72ASCII := strings.Repeat("a", 72)
	pass73ASCII := strings.Repeat("a", 73)
	pass72UTF8 := strings.Repeat("密", 24) // 24 * 3 = 72 bytes
	pass75UTF8 := strings.Repeat("密", 25) // 25 * 3 = 75 bytes

	if _, err := users.Create(superAdmin, "user-72-ascii", pass72ASCII, models.RoleUser); err != nil {
		t.Fatalf("Create 72-byte ASCII failed: %v", err)
	}
	if _, err := users.Create(superAdmin, "user-72-utf8", pass72UTF8, models.RoleUser); err != nil {
		t.Fatalf("Create 72-byte UTF-8 failed: %v", err)
	}
	if _, err := users.Create(superAdmin, "user-73-ascii", pass73ASCII, models.RoleUser); !errors.Is(err, ErrPasswordInvalid) {
		t.Fatalf("Create 73-byte ASCII err = %v, want ErrPasswordInvalid", err)
	}
	if _, err := users.Create(superAdmin, "user-75-utf8", pass75UTF8, models.RoleUser); !errors.Is(err, ErrPasswordInvalid) {
		t.Fatalf("Create 75-byte UTF-8 err = %v, want ErrPasswordInvalid", err)
	}

	registered, err := accounts.Register("reg-72-ascii", pass72ASCII)
	if err != nil {
		t.Fatalf("Register 72-byte ASCII failed: %v", err)
	}
	if _, err := accounts.Register("reg-73-ascii", pass73ASCII); !errors.Is(err, ErrPasswordInvalid) {
		t.Fatalf("Register 73-byte ASCII err = %v, want ErrPasswordInvalid", err)
	}
	if _, err := accounts.Update(registered.ID, pass72ASCII, nil, &pass73ASCII, "", registered.AuthVersion); !errors.Is(err, ErrPasswordInvalid) {
		t.Fatalf("Update 73-byte ASCII err = %v, want ErrPasswordInvalid", err)
	}
	if _, err := accounts.Update(registered.ID, pass72ASCII, nil, &pass72UTF8, "", registered.AuthVersion); err != nil {
		t.Fatalf("Update 72-byte UTF-8 failed: %v", err)
	}
}
