package auth

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/unluckythoughts/go-microservice/v2/tools/web"
	"github.com/unluckythoughts/go-microservice/v2/utils"
	"gorm.io/gorm"
)

// LogoutHandler handles user logout requests
// example path: GET .../logout
func (s *Service) LogoutHandler(r web.Request) (any, error) {
	// Invalidate bearer token if present so it cannot be reused after logout
	authHeader := r.GetHeader("Authorization")
	if strings.HasPrefix(authHeader, "Bearer ") {
		token := strings.TrimPrefix(authHeader, "Bearer ")
		if err := s.invalidateToken(token); err != nil {
			r.GetContext().Sugar().Warnw("failed to add token to invalidation list", "error", err)
		}
	}

	// Purge naturally expired revocation entries without blocking the response
	s.cleanupExpiredTokensAsync()

	// Clear the session and invalidate the cookie
	err := r.GetContext().ClearSession()
	if err != nil {
		return nil, err
	}
	return "logout successful", nil
}

// LoginHandler handles user login requests
// example path: POST .../login
func (s *Service) LoginHandler(r web.Request) (any, error) {
	details := Credentials{}
	err := r.GetValidatedBody(&details)
	if err != nil {
		return "", err
	}

	if details.Email == "" && details.Mobile == "" {
		return "", web.NewError(http.StatusBadRequest, fmt.Errorf("email or mobile is required"))
	}

	if details.Mobile != "" {
		user, ok, err := s.VerifyUserPasswordByMobile(details.Mobile, details.Password)
		if err != nil {
			return "", err
		}

		if !ok {
			return "", fmt.Errorf("invalid mobile or password")
		}
		return s.getAuthResponse(r.GetContext(), user)
	}

	user, ok, err := s.VerifyUserPasswordByEmail(details.Email, details.Password)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("invalid email or password")
	}

	return s.getAuthResponse(r.GetContext(), user)
}

// SendTokenHandler handles the creation of a verification token for a given target (email or mobile)
// example path: PATCH .../verify/:target?type=(email or mobile)
func (s *Service) SendTokenHandler(r web.Request) (any, error) {
	targetType := r.GetURLParam("type")
	target := r.GetRouteParam("target")

	if target == "" {
		return nil, web.NewError(http.StatusBadRequest, fmt.Errorf("target is required"))
	}

	target = strings.TrimSpace(target)

	switch targetType {
	case "email", "":
		if !utils.IsEmail(target) {
			return nil, web.NewError(http.StatusBadRequest, fmt.Errorf("invalid email format"))
		}
	case "mobile":
		if !utils.IsMobile(target) {
			return nil, web.NewError(http.StatusBadRequest, fmt.Errorf("invalid mobile number format"))
		}
	default:
		return nil, web.NewError(http.StatusBadRequest, fmt.Errorf("invalid target type: must be 'email' or 'mobile'"))
	}

	token, err := s.CreateVerifyToken(target)
	if err != nil {
		return nil, web.NewError(http.StatusInternalServerError, err)
	}

	switch targetType {
	case "email", "":
		r.GetContext().Sugar().Info("verification token created for email", "email", target, "token", token)
		// TODO: send verification email to the user with the token
	case "mobile":
		r.GetContext().Sugar().Info("verification token created for mobile", "mobile", target, "token", token)
		// TODO: send verification SMS to the user with the token
	}

	return "verification token created successfully", nil

}

// VerifyTokenHandler handles the verification of a token for a given target (email or mobile)
// example path: GET .../verify/:target/:token
func (s *Service) VerifyTokenHandler(r web.Request) (any, error) {
	target := r.GetRouteParam("target")
	token := r.GetRouteParam("token")

	if token == "" {
		return nil, web.NewError(http.StatusBadRequest, fmt.Errorf("verification token is required"))
	}

	ok, err := s.VerifyToken(target, token)
	if err != nil {
		if errors.Is(err, ErrExpiredToken) {
			return nil, web.NewError(http.StatusBadRequest, err)
		} else if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, web.NewError(http.StatusBadRequest, fmt.Errorf("invalid verification token"))
		}
		return nil, web.NewError(http.StatusInternalServerError, err)
	}

	return ok, nil
}

// GetRegisterHandlerForUserRole returns a handler for user registration with a specific role
// example path: POST .../register
func (s *Service) GetRegisterHandlerForUserRole(role Role) web.Handler {
	return func(r web.Request) (any, error) {
		details := RegisterRequest{}
		err := r.GetValidatedBody(&details)
		if err != nil {
			return nil, err
		}

		if details.Email == "" && details.Mobile == "" {
			return nil, web.NewError(http.StatusBadRequest, fmt.Errorf("email or mobile is required"))
		}

		user := User{
			Name:     details.Name,
			Email:    details.Email,
			Role:     role,
			Password: details.Password,
		}

		if details.Mobile != "" {
			err := user.Mobile.Set(details.Mobile)
			if err != nil {
				return nil, web.NewError(http.StatusBadRequest, fmt.Errorf("invalid mobile number: %w", err))
			}
		}

		if user.Email != "" && s.IsVerified(user.Email) {
			user.EmailVerified = true
		}

		if user.Mobile.String() != "" && s.IsVerified(user.Mobile.String()) {
			user.MobileVerified = true
		}

		err = s.CreateUser(&user)
		if err != nil {
			return nil, web.NewError(http.StatusInternalServerError, err)
		}

		return "user registered successfully", nil
	}
}

// GetUser returns the currently authenticated user
// example path: GET .../user
func (s *Service) GetUserHandler(r web.Request) (any, error) {
	user, err := GetAuthenticatedUser(r)
	if err != nil {
		return nil, err
	}

	return user, nil
}

// UpdateUserHandler handles user profile update requests
// example path: PUT .../user
func (s *Service) UpdateUserHandler(r web.Request) (any, error) {
	user, err := GetAuthenticatedUser(r)
	if err != nil {
		return nil, err
	}

	body := UpdateUserRequest{}
	err = r.GetValidatedBody(&body)
	if err != nil {
		return nil, err
	}

	new_user := User{
		Name:  body.Name,
		Email: body.Email,
	}
	new_user.Mobile.Set(body.Mobile)

	if new_user.Email != "" && new_user.Email != user.Email {
		new_user.EmailVerified = false
	}

	if new_user.Mobile != "" && new_user.Mobile != user.Mobile {
		new_user.MobileVerified = false
	}

	err = s.UpdateUserPartial(user.ID, new_user)
	if err != nil {
		return nil, err
	}

	return "user updated successfully", nil
}

// ChangePasswordHandler handles password change requests for authenticated users
// example path: POST .../user/change-password
func (s *Service) ChangePasswordHandler(r web.Request) (any, error) {
	user, err := GetAuthenticatedUser(r)
	if err != nil {
		return nil, err
	}

	body := ChangePasswordRequest{}
	err = r.GetValidatedBody(&body)
	if err != nil {
		return nil, err
	}

	err = s.ChangeUserPassword(user.ID, body.OldPassword, body.NewPassword)
	if err != nil {
		return nil, err
	}

	return "password changed successfully", nil
}

func getResetTarget(user *User, targetType string) (string, string, error) {
	if targetType == "email" && user.Email != "" {
		return user.Email + ":email-reset-password", "email", nil
	}

	if targetType == "mobile" && user.Mobile.String() != "" {
		return user.Mobile.String() + ":mobile-reset-password", "mobile", nil
	}

	if user.Email != "" {
		return user.Email + ":email-reset-password", "email", nil
	}

	if user.Mobile.String() != "" {
		return user.Mobile.String() + ":mobile-reset-password", "mobile", nil
	}

	return "", "", fmt.Errorf("user has neither email nor mobile")
}

func (s *Service) getTarget(target string) (string, bool) {
	if target == "" {
		return "", false
	}

	vals := strings.Split(target, ":")
	if len(vals) < 2 {
		return "", false
	}

	switch vals[len(vals)-1] {
	case "email-reset-password", "mobile-reset-password":
		return strings.Join(vals[:len(vals)-1], ":"), true
	}

	return "", false
}

// ResetPasswordHandler handles password reset requests
// example path: GET .../user/reset-password/:target?type=(email or mobile)
func (s *Service) ResetPasswordHandler(r web.Request) (any, error) {
	targetType := r.GetURLParam("type")
	target := r.GetRouteParam("target")

	if target == "" {
		return nil, web.NewError(http.StatusBadRequest, fmt.Errorf("target is required"))
	}

	target = strings.TrimSpace(target)

	switch targetType {
	case "email", "":
		if !utils.IsEmail(target) {
			return nil, web.NewError(http.StatusBadRequest, fmt.Errorf("invalid email format"))
		}
	case "mobile":
		if !utils.IsMobile(target) {
			return nil, web.NewError(http.StatusBadRequest, fmt.Errorf("invalid mobile number format"))
		}
	default:
		return nil, web.NewError(http.StatusBadRequest, fmt.Errorf("invalid target type: must be 'email' or 'mobile'"))
	}

	var user User
	err := s.db.Where("email = ? OR mobile = ?", target, target).First(&user).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, web.NewError(http.StatusNotFound, fmt.Errorf("user not found for the given target"))
		}
		return nil, web.NewError(http.StatusInternalServerError, err)
	}

	currentUser, err := GetAuthenticatedUser(r)
	if err != nil {
		return nil, web.NewError(http.StatusUnauthorized, err)
	}

	if currentUser.ID != user.ID {
		return nil, web.NewError(http.StatusForbidden, fmt.Errorf("cannot reset password for another user"))
	}

	target, targetType, err = getResetTarget(&user, targetType)
	if err != nil {
		return nil, web.NewError(http.StatusInternalServerError, err)
	}

	token, err := s.CreateVerifyToken(target)
	if err != nil {
		return nil, web.NewError(http.StatusInternalServerError, err)
	}

	switch targetType {
	case "email", "":
		r.GetContext().Sugar().Info("verification token created for email", "email", target, "token", token)
		// TODO: send verification email to the user with the token
	case "mobile":
		r.GetContext().Sugar().Info("verification token created for mobile", "mobile", target, "token", token)
		// TODO: send verification SMS to the user with the token
	}

	return "verification token created successfully", nil

}

// UpdatePasswordHandler handles password reset requests using a verification token
// example path: POST .../user/update-password
func (s *Service) UpdatePasswordHandler(r web.Request) (any, error) {
	body := UpdatePasswordRequest{}
	err := r.GetValidatedBody(&body)
	if err != nil {
		return nil, err
	}

	v, err := s.GetVerification(body.VerifyToken)
	if err != nil {
		return nil, err
	}

	target, ok := s.getTarget(v.Target)
	if !ok {
		return nil, web.NewError(http.StatusInternalServerError, fmt.Errorf("invalid verification target"))
	}

	var user User
	err = s.db.Where("email = ? OR mobile = ?", target, target).First(&user).Error
	if err != nil {
		return nil, web.NewError(http.StatusInternalServerError, fmt.Errorf("user not found for the given verification token"))
	}

	err = s.UpdateUserPassword(user.ID, body.NewPassword)
	if err != nil {
		return nil, err
	}

	return "password reset successful", nil
}
