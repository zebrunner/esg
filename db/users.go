package db

import (
	"database/sql"
	"fmt"
	"net/http"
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

var ErrUserDeactivated = utils.AuthApiErr("This user is deactivated. Contact your administrator.")

func userStoreErr(name string, err error) *utils.APIError {
	log.WithError(err).WithField("user", name).Error("Failed to process user data")
	return utils.InternalApiErr("The user could not be checked because ESG cannot reach its user database.", err)
}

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
		return "", &utils.APIError{Status: http.StatusBadRequest, Message: "A user with this name already exists."}
	}

	pwd, err := generatePassword()
	if err != nil {
		return "", userStoreErr(name, err)
	}

	passwordHash, err := bcrypt.GenerateFromPassword([]byte(pwd), bcrypt.DefaultCost)
	if err != nil {
		return "", userStoreErr(name, err)
	}

	createQuery := `INSERT INTO users (name, password) VALUES ($1, $2)`
	_, err = config.DbConnection.Exec(createQuery, name, string(passwordHash))
	if err != nil {
		return "", userStoreErr(name, err)
	}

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
			return nil, utils.NotFoundApiErr(fmt.Sprintf("User %s was not found.", name))
		} else {
			return nil, userStoreErr(name, err)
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
		return userStoreErr(name, err)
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
			return "", userStoreErr(name, err)
		}
	} else {
		password = *pwd
	}

	passwordHash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", userStoreErr(name, err)
	}

	refreshQuery := `UPDATE users SET password = $1, updated_at = now() WHERE id = $2`
	_, err = config.DbConnection.Exec(refreshQuery, passwordHash, user.ID)
	if err != nil {
		return "", userStoreErr(name, err)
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
		return userStoreErr(name, err)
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
		return utils.AuthApiErr("Provide a username and password.")
	}

	user, apiErr := GetUser(name)
	if apiErr != nil {
		return apiErr
	}

	err := bcrypt.CompareHashAndPassword([]byte(user.Password), []byte(password))
	if err != nil {
		return utils.AuthApiErr("The username or password is incorrect.")
	}
	if !user.IsActive {
		return ErrUserDeactivated
	}
	return nil
}
