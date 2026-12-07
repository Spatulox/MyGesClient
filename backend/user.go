package backend

import (
	. "MyGesClient/api"
	. "MyGesClient/log"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"

	. "MyGesClient/structures"

	. "MyGesClient/db"
)

// Function called by the front end
// ------------------------------------------------ //

/*
Verifie if the user exists on myges
*/
func (a *App) VerifyUser(username string, password string) (string, error) {

	//Log.Debug(fmt.Sprintf("VerifyUser"))
	// Check the api if this is the right informations
	_, err := GESLogin(username, password)

	if err != nil {
		Log.Error("Impossible to connect to Myges")
		return createMessage("Impossible to connect to MyGes, bad username or password"), err
	}

	/*err := a.initUser()
	if err != nil {
		Log.Error(fmt.Sprintf("Wrong username or password: %v", err))
		return "", fmt.Errorf("Wrong username or password: %v", err)
	}*/

	// If correct infos
	// Create the local user

	//Log.Debug(fmt.Sprintf("CheckUserExist"))
	a.dbWg.Add(1)
	a.dbMutex.Lock()
	res, err := CheckUserExist(a.db, username)
	a.dbMutex.Unlock()
	a.dbWg.Done()

	if err != nil {
		Log.Error(fmt.Sprintf("User already exist : %v", err))
		return "", err
	}

	if res {
		return "", fmt.Errorf("L'utilisateur existe déjà, impossible de créer un compte")
	}

	//Log.Debug(fmt.Sprintf("CreateUser"))
	a.dbWg.Add(1)
	a.dbMutex.Lock()
	user, err := CreateUser(a.db, username)
	a.dbMutex.Unlock()
	a.dbWg.Done()
	if !user {
		Log.Error(fmt.Sprintf("Impossible to save your info in local DB : %v", err))
		return createMessage("Impossible to save your info in local DB"), err
	}

	if err := a.setPassword(username, password); err != nil {
		Log.Error(fmt.Sprintf("Impossible to save your password : %v", err))
		return createMessage("Impossible to save your password"), err
	}

	//Log.Debug(fmt.Sprintf("InitPart()"))

	err = a.initUser()
	if err != nil {
		Log.Error(fmt.Sprintf("Wrong username or password: %v", err))
		return "", fmt.Errorf("Wrong username or password: %v", err)
	}

	a.connectOrWaitForInternet()

	// Doing a GlobalRefresh to have data stored. The account is created at this
	// point: a failure must not be reported as a failed creation (trying again
	// would say the account already exists), the background tasks retry it.
	_, err = a.refreshCurrentWeek()
	if err != nil {
		Log.Error(fmt.Sprintf("Account created, but the first refresh failed: %v", err))
		return createMessage("Compte créé, les données seront synchronisées en arrière-plan"), nil
	}

	Log.Infos("Your datas have beed correctely saved")
	return createMessage("Your datas have been correctely saved"), nil
}

func (a *App) GetUserData() (*UserSettings, error) {

	user, err := GetUser(a.db)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}

	return &user, nil
}

func (a *App) UpdateUserEula() (bool, error) {

	_, err := UpdateUserEula(a.db)
	if err != nil {
		return false, err
	}
	return true, nil
}

func (a *App) UpdateUserTheme(value string) (bool, error) {
	_, err := UpdateUserTheme(a.db, value)
	if err != nil {
		return false, err
	}
	return true, nil
}

// ------------------------------------------------ //

func (a *App) GetProfile() (string, error) {

	if a.getAPI() == nil {
		return createMessage("Internal error"), fmt.Errorf("Impossible to retrieve your profile no internet connexion")
	}
	api := a.getAPI()
	return api.GetProfile()
}

func (a *App) GetYears() (string, error) {
	api := a.getAPI()
	if api == nil {
		return createMessage("Internal error"), fmt.Errorf("GESapi instance is nil")
	}
	return api.GetYears()
}

func (a *App) DeconnectUser() error {
	a.deleteAPI()
	a.deleteAPIUser()
	a.setKnownYears(nil) // the years of the next account are read at its connection
	return DeconnectUser(a.db)
}

// Update the local password, but check the new right password in myges
func (a *App) UpdateUserPassword(username string, password string) (bool, error) {

	// A.initUser() init the user from the DB, not from the api
	// Check the api if this is the right informations
	userApi, err := GESLogin(username, password)

	if err != nil {
		Log.Error("Impossible to connect to Myges")
		return false, fmt.Errorf("Impossible to connect to MyGes, bad username or password")
	}

	exists, err := CheckUserExist(a.db, username)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, fmt.Errorf("Aucun compte local ne correspond à l'utilisateur %s", username)
	}

	if err := a.setPassword(username, password); err != nil {
		return false, err
	}

	// Only switch the API session if the updated account is the one currently in use
	if a.getAPIUser().Username == username {
		user, err := GetUser(a.db)
		if err != nil {
			return false, err
		}
		user.Password = password
		a.setAPIUser(user)
		a.setAPI(userApi)

		// The password was missing at startup: finish starting the app
		if a.GetStartupStatus() == StatusPasswordMissing {
			a.connectOrWaitForInternet()
		}
	}

	return true, nil
}

// IsPasswordStoredInClear reports whether the password of the selected
// account is stored in clear text in the local database, because no OS
// keyring was available (e.g. a Linux desktop without gnome-keyring/KWallet).
func (a *App) IsPasswordStoredInClear() bool {
	username := a.getAPIUser().Username
	if username == "" || a.creds == nil {
		return false
	}
	stored, err := a.creds.IsStoredInDatabase(username)
	if err != nil {
		Log.Error(fmt.Sprintf("Impossible to check where the password is stored: %v", err))
		return false
	}
	return stored
}

// setPassword stores the password of username (OS keyring, or DB as a fallback).
func (a *App) setPassword(username, password string) error {
	a.dbWg.Add(1)
	defer a.dbWg.Done()
	return a.creds.SetPassword(username, password)
}

// checkPassword checks password against the one saved for username. If the
// saved one cannot be retrieved (keyring wiped or locked), MyGes checks it
// and it is saved again.
func (a *App) checkPassword(username, password string) error {
	saved, err := a.creds.GetPassword(username)
	switch {
	case err == nil:
		if subtle.ConstantTimeCompare([]byte(saved), []byte(password)) != 1 {
			return ErrBadCredentials
		}
		return nil

	case isPasswordError(err):
		Log.Infos(fmt.Sprintf("Saved password unavailable (%v), checking it with MyGes", err))
		if _, err := GESLogin(username, password); err != nil {
			if errors.Is(err, ErrUnauthorized) {
				return ErrBadCredentials
			}
			return fmt.Errorf("mot de passe introuvable localement et impossible de le vérifier auprès de MyGes : %w", err)
		}
		return a.setPassword(username, password)

	default:
		if errors.Is(err, sql.ErrNoRows) {
			return ErrBadCredentials
		}
		return err
	}
}

func (a *App) GetRegisteredUsers() ([]UserSettings, error) {
	return GetRegisteredUsers(a.db)
}

func (a *App) ConnectUser(username string, password string) (UserSettings, error) {
	err := a.checkPassword(username, password)
	if err == nil {
		a.dbWg.Add(1)
		a.dbMutex.Lock()
		err = ConnectUser(a.db, username)
		a.dbMutex.Unlock()
		a.dbWg.Done()
	}
	if err != nil {
		Log.Error(fmt.Sprintf("Impossible to connect : %v", err))
		return UserSettings{}, fmt.Errorf("Impossible to connect, make sure the account exist and username and password are correct: %w", err)
	}

	if err := a.initUser(); err != nil {
		return UserSettings{}, err
	}

	a.connectOrWaitForInternet()

	return a.getAPIUser(), nil
}

func (a *App) DeleteOldData() bool {
	a.dbWg.Add(1)
	a.dbMutex.Lock()
	defer a.dbMutex.Unlock()
	defer a.dbWg.Done()

	if err := DeleteOldData(a.db); err != nil {
		Log.Error(err.Error())
		return false
	}
	return true
}
