package db

import (
	"database/sql"
	"fmt"
	"sync"

	"github.com/zebrunner/esg/config"
	"github.com/zebrunner/esg/utils"

	pgx "github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/sethvargo/go-password/password"
	log "github.com/sirupsen/logrus"
	"golang.org/x/crypto/bcrypt"
)

var mutexDB = &sync.RWMutex{}

type User struct {
	ID        int `db:"id"`
	Name      string
	Password  string
	IsActive  bool `db:"is_active"`
	CreatedAt pgtype.Timestamp
	UpdatedAt pgtype.Timestamp
	DeletedAt pgtype.Timestamp
}

func generatePassword() (string, error) {
	passwordLength := 16
	digitCount := 5
	symbolCount := 0
	noUpper := false
	allowRepeat := true
	return password.Generate(passwordLength, digitCount, symbolCount, noUpper, allowRepeat)
}

func CreateUser(name string) (string, *utils.APIError) {
	dbUser, _ := GetUser(name)
	if dbUser != nil {
		return "", utils.InvalidApiRequestErr("user with this name already exists")
	}

	pwd, err := generatePassword()
	if err != nil {
		return "", utils.InternalApiErr("failed to generate password", err)
	}

	passwordHash, err := bcrypt.GenerateFromPassword([]byte(pwd), bcrypt.DefaultCost)
	if err != nil {
		return "", utils.InternalApiErr("failed to hash password", err)
	}

	createQuery := `INSERT INTO users (name, password) VALUES ($1, $2)`
	_, err = config.DbConnection.Exec(createQuery, name, string(passwordHash))
	if err != nil {
		return "", utils.InternalApiErr("failed to save user to database", err)
	}

	log.WithField("user", name).Debug("User created successfully")
	return pwd, nil
}

func GetUser(name string) (*User, *utils.APIError) {
	getQuery := `SELECT id, name, password, is_active FROM users WHERE is_deleted = false AND name = $1`
	user := User{}
	mutexDB.Lock()
	err := config.DbConnection.Get(&user, getQuery, name)
	mutexDB.Unlock()
	if err != nil {
		if err == pgx.ErrNoRows || err == sql.ErrNoRows {
			return nil, utils.NotFoundApiErr(fmt.Sprintf("user with name %s not found", name))
		} else {
			return nil, utils.InternalApiErr("failed to read user from database", err)
		}
	}

	return &user, nil
}

func ActivationUser(name string, isActive bool) *utils.APIError {
	user, apiErr := GetUser(name)
	if apiErr != nil {
		return apiErr
	}

	invalidateQuery := `UPDATE users SET is_active = $1, updated_at = now() WHERE users.id = $2`
	_, err := config.DbConnection.Exec(invalidateQuery, isActive, user.ID)
	if err != nil {
		return utils.InternalApiErr("failed to update user in database", err)
	}

	return nil
}

func RefreshToken(name string, pwd *string) (string, *utils.APIError) {
	user, apiErr := GetUser(name)
	if apiErr != nil {
		return "", apiErr
	}

	password := ""
	if pwd == nil {
		var err error
		password, err = generatePassword()
		if err != nil {
			return "", utils.InternalApiErr("failed to generate password", err)
		}
	} else {
		password = *pwd
	}

	passwordHash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", utils.InternalApiErr("failed to hash password", err)
	}

	refreshQuery := `UPDATE users SET password = $1, updated_at = now() WHERE id = $2`
	_, err = config.DbConnection.Exec(refreshQuery, passwordHash, user.ID)
	if err != nil {
		return "", utils.InternalApiErr("failed to update user in database", err)
	}

	return password, nil
}

func DeleteUser(name string) *utils.APIError {
	user, apiErr := GetUser(name)
	if apiErr != nil {
		return apiErr
	}

	deleteQuery := `UPDATE users SET is_deleted=true WHERE id = $1`
	_, err := config.DbConnection.Exec(deleteQuery, user.ID)
	if err != nil {
		return utils.InternalApiErr("failed to delete user from database", err)
	}

	return nil
}

func GetWorkspace(name string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("failed to get workspace for user: %s", name)
	}
	return name, nil
}

func CheckAuth(name, password string) *utils.APIError {
	if name == "" || password == "" {
		return utils.AuthApiErr("failed to get auth credentials")
	}

	user, apiErr := GetUser(name)
	if apiErr != nil {
		return apiErr
	}

	err := bcrypt.CompareHashAndPassword([]byte(user.Password), []byte(password))
	if err != nil {
		return utils.AuthApiErr("provided credentials not valid")
	}
	if !user.IsActive {
		return utils.AuthApiErr("user deactivated, authorization not allowed")
	}
	return nil
}
