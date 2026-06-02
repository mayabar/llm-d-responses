package common

type JsonError struct {
	Code    int
	Message string
}

func NewJsonError(code int, msg string) *JsonError {
	return &JsonError{Code: code, Message: msg}
}
