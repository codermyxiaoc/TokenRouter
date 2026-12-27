package jsonutil

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// 普通和批量请求使用不同的 metadata 约定，保留所有相同拼写的重复键检查。
func TestMetadataKeyCase(t *testing.T) {
	for _, tc := range []struct {
		body            string
		batch, conflict bool
	}{
		{`{"metadata":{"Batch":"1","batch":"2"}}`, false, false},
		{`{"metadata":{"batch":"1","batch":"2"}}`, false, true},
		{`{"metadata":{"user_id":"1","USER_ID":"2"}}`, false, true},
		{`{"metadata":{"user_id":"1","USER_ID":"2"}}`, true, false},
		{`{"MODEL":"1","model":"2"}`, false, true},
	} {
		_, conflict := ConflictingField("application/json", []byte(tc.body), tc.batch)
		require.Equal(t, tc.conflict, conflict, tc.body)
	}
}

// 文件名内部的分号属于字符串，带扩展编码的真实字段名仍应拒绝。
func TestMultipartConflictQuotedFilename(t *testing.T) {
	require.False(t, hasExtendedNameParam(`form-data; name="file"; filename="图; name* notes.png"`))
	require.False(t, hasExtendedNameParam(`form-data; name="file"; filename="a\"; name* notes.png"`))
	for _, space := range []string{" ", "\t", "\u00a0", "\u2003"} {
		require.True(t, hasExtendedNameParam(`form-data; name="file";`+space+"name*=UTF-8''file"))
	}
}
