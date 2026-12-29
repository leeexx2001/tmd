package utils

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-resty/resty/v2"
	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ==================== ScreenName 测试 ====================

func TestNormalizeScreenName(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "带@前缀",
			input:    "@twitteruser",
			expected: "twitteruser",
		},
		{
			name:     "不带@前缀",
			input:    "twitteruser",
			expected: "twitteruser",
		},
		{
			name:     "仅一个@被剥离",
			input:    "@@twitteruser",
			expected: "@twitteruser",
		},
		{
			name:     "空字符串",
			input:    "",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, NormalizeScreenName(tt.input))
		})
	}
}

func TestIsValidScreenName(t *testing.T) {
	tests := []struct {
		name       string
		screenName string
		expected   bool
	}{
		{
			name:       "普通用户名",
			screenName: "twitteruser",
			expected:   true,
		},
		{
			name:       "带下划线",
			screenName: "user_name_123",
			expected:   true,
		},
		{
			name:       "15字符边界",
			screenName: "user_name_1234",
			expected:   true,
		},
		{
			name:       "空字符串",
			screenName: "",
			expected:   false,
		},
		{
			name:       "超过15字符",
			screenName: "user_name_123456",
			expected:   false,
		},
		{
			name:       "带连字符",
			screenName: "user-name",
			expected:   false,
		},
		{
			name:       "带@前缀",
			screenName: "@twitteruser",
			expected:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, IsValidScreenName(tt.screenName))
		})
	}
}

// ==================== PathExists 测试 ====================

func TestPathExists(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "path_exists_test")
	require.NoError(t, err)
	defer os.RemoveAll(tempDir)

	tests := []struct {
		name     string
		setup    func(t *testing.T) string
		expected bool
		wantErr  bool
	}{
		{
			name: "存在的文件",
			setup: func(t *testing.T) string {
				f, _ := os.CreateTemp(tempDir, "exist_*.txt")
				f.Close()
				return f.Name()
			},
			expected: true,
			wantErr:  false,
		},
		{
			name: "存在的目录",
			setup: func(t *testing.T) string {
				d, _ := os.MkdirTemp(tempDir, "exist_dir")
				return d
			},
			expected: true,
			wantErr:  false,
		},
		{
			name: "不存在的路径",
			setup: func(t *testing.T) string {
				return filepath.Join(tempDir, "non_existent_file.txt")
			},
			expected: false,
			wantErr:  false,
		},
		{
			name: "符号链接",
			setup: func(t *testing.T) string {
				target, err := os.CreateTemp(tempDir, "target_*.txt")
				require.NoError(t, err)
				require.NoError(t, target.Close())
				link := filepath.Join(tempDir, "symlink.txt")
				if err := os.Symlink(target.Name(), link); err != nil {
					t.Skipf("symlink unsupported on this platform/user: %v", err)
				}
				return link
			},
			expected: true,
			wantErr:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := tt.setup(t)
			exists, err := PathExists(path)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expected, exists)
			}
		})
	}
}

// ==================== UniquePath 测试 ====================

func TestUniquePath(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "unique_path_test")
	require.NoError(t, err)
	defer os.RemoveAll(tempDir)

	tests := []struct {
		input    string
		expected string
	}{
		{"hello", "hello"},
		{"hello", "hello(1)"},
		{"hello", "hello(2)"},
		{"hello(2))", "hello(2))"},
		{"hello(2))", "hello(2))(1)"},
		{"file.txt", "file.txt"},
		{"file.txt", "file(1).txt"},
		{"file(5).txt", "file(5).txt"},     // 已存在的路径返回原路径，递增在调用方处理
		{"file(abc).txt", "file(abc).txt"}, // 非数字括号不会递增
	}

	for _, test := range tests {
		path := filepath.Join(tempDir, test.input)
		path, err = UniquePath(path)
		require.NoError(t, err)

		assert.Equal(t, test.expected, filepath.Base(path))

		err = os.Mkdir(path, 0755)
		require.NoError(t, err)
	}
}

func TestUniquePath_WithFiles(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "unique_path_file_test")
	require.NoError(t, err)
	defer os.RemoveAll(tempDir)

	// 测试文件路径唯一化
	basePath := filepath.Join(tempDir, "testfile.txt")

	// 创建第一个文件
	f1, err := os.Create(basePath)
	require.NoError(t, err)
	f1.Close()

	// 获取唯一路径应该是 testfile(1).txt
	path2, err := UniquePath(basePath)
	require.NoError(t, err)
	assert.Equal(t, "testfile(1).txt", filepath.Base(path2))

	// 创建第二个文件
	f2, err := os.Create(path2)
	require.NoError(t, err)
	f2.Close()

	// 获取唯一路径应该是 testfile(2).txt
	path3, err := UniquePath(basePath)
	require.NoError(t, err)
	assert.Equal(t, "testfile(2).txt", filepath.Base(path3))
}

func TestUniquePath_RejectsEmptyPath(t *testing.T) {
	_, err := UniquePath("")
	assert.ErrorIs(t, err, ErrEmptyPath)

	_, err = NewUniquePathResolver().UniquePath("")
	assert.ErrorIs(t, err, ErrEmptyPath)
}

func TestUniquePath_PreservesDotfileName(t *testing.T) {
	tempDir := t.TempDir()
	basePath := filepath.Join(tempDir, ".env")
	require.NoError(t, os.WriteFile(basePath, []byte("test"), 0o600))

	uniquePath, err := UniquePath(basePath)
	require.NoError(t, err)
	assert.Equal(t, ".env(1)", filepath.Base(uniquePath))
}

func TestUniquePathResolver_ReservesPathsBeforeWrite(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "unique_path_resolver_test")
	require.NoError(t, err)
	defer os.RemoveAll(tempDir)

	resolver := NewUniquePathResolver()
	basePath := filepath.Join(tempDir, "tweet.jpg")

	path1, err := resolver.UniquePath(basePath)
	require.NoError(t, err)
	assert.Equal(t, "tweet.jpg", filepath.Base(path1))

	path2, err := resolver.UniquePath(basePath)
	require.NoError(t, err)
	assert.Equal(t, "tweet(1).jpg", filepath.Base(path2))

	path3, err := resolver.UniquePath(basePath)
	require.NoError(t, err)
	assert.Equal(t, "tweet(2).jpg", filepath.Base(path3))
}

func TestUniquePathResolver_ZeroValue(t *testing.T) {
	var resolver UniquePathResolver
	basePath := filepath.Join(t.TempDir(), "tweet.jpg")

	path1, err := resolver.UniquePath(basePath)
	require.NoError(t, err)
	assert.Equal(t, "tweet.jpg", filepath.Base(path1))

	path2, err := resolver.UniquePath(basePath)
	require.NoError(t, err)
	assert.Equal(t, "tweet(1).jpg", filepath.Base(path2))
}

func TestUniquePathResolver_NormalizesAbsolutePaths(t *testing.T) {
	resolver := NewUniquePathResolver()
	absolutePath := filepath.Join(t.TempDir(), "tweet.jpg")
	workingDir, err := os.Getwd()
	require.NoError(t, err)
	relativePath, err := filepath.Rel(workingDir, absolutePath)
	require.NoError(t, err)

	path1, err := resolver.UniquePath(absolutePath)
	require.NoError(t, err)
	assert.Equal(t, "tweet.jpg", filepath.Base(path1))

	path2, err := resolver.UniquePath(relativePath)
	require.NoError(t, err)
	assert.Equal(t, "tweet(1).jpg", filepath.Base(path2))
}

func TestUniquePathResolver_UsesPlatformPathSemantics(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows paths are case-insensitive")
	}

	resolver := NewUniquePathResolver()
	tempDir := t.TempDir()

	path1, err := resolver.UniquePath(filepath.Join(tempDir, "Tweet.jpg"))
	require.NoError(t, err)
	assert.Equal(t, "Tweet.jpg", filepath.Base(path1))

	path2, err := resolver.UniquePath(filepath.Join(tempDir, "tweet.jpg"))
	require.NoError(t, err)
	assert.Equal(t, "tweet(1).jpg", filepath.Base(path2))
}

// ==================== WinFileNameWithMaxLen 测试 ====================

func TestWinFileNameWithMaxLen(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		maxLen   int
		expected string
	}{
		{
			name:     "短文本在限制内",
			input:    "hello",
			maxLen:   10,
			expected: "hello",
		},
		{
			name:     "文本超出限制",
			input:    "hello world this is a long text",
			maxLen:   10,
			expected: "hello worl",
		},
		{
			name:     "零长度限制",
			input:    "hello",
			maxLen:   0,
			expected: "",
		},
		{
			name:     "负数限制",
			input:    "hello",
			maxLen:   -1,
			expected: "",
		},
		{
			name:     "特殊字符处理",
			input:    "file<name>:test",
			maxLen:   10,
			expected: "filenamete",
		},
		{
			name:     "换行符处理",
			input:    "hello\nworld",
			maxLen:   8,
			expected: "hello wo",
		},
		{
			name:     "回车符移除",
			input:    "hello\rworld",
			maxLen:   20,
			expected: "helloworld",
		},
		{
			name:     "Unicode文本",
			input:    "比基尼测试文本",
			maxLen:   10,
			expected: "比基尼",
		},
		{
			name:     "URL移除",
			input:    "https://example.com/file",
			maxLen:   20,
			expected: "", // URL正则表达式会移除整个URL
		},
		{
			name:     "Windows非法字符",
			input:    `file|name<>:*?"\/`,
			maxLen:   20,
			expected: "filename",
		},
		{
			name:     "Windows保留设备名",
			input:    "CON.txt",
			maxLen:   20,
			expected: "_CON.txt",
		},
		{
			name:     "Windows保留端口名忽略大小写",
			input:    "lpt9.log",
			maxLen:   20,
			expected: "_lpt9.log",
		},
		{
			name:     "截断后形成Windows保留名",
			input:    "CONSOLE",
			maxLen:   3,
			expected: "_CO",
		},
		{
			name:     "非保留端口名",
			input:    "COM0.txt",
			maxLen:   20,
			expected: "COM0.txt",
		},
		{
			name:     "尾随点和空格",
			input:    "filename. ",
			maxLen:   20,
			expected: "filename",
		},
		{
			name:     "控制字符",
			input:    "file\x00\x01\t\x7fname",
			maxLen:   20,
			expected: "filename",
		},
		{
			name:     "组合情况",
			input:    "https://example.com/path/file|name\nwith_invalid\rchars",
			maxLen:   DefaultMaxFileNameLen,
			expected: " with_invalidchars",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := WinFileNameWithMaxLen(tt.input, tt.maxLen)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestWinFileNameWithMaxLenStable(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		maxLen   int
		expected string
	}{
		{
			name:     "short text unchanged",
			input:    "hello",
			maxLen:   10,
			expected: "hello",
		},
		{
			name:     "trailing dot preserved",
			input:    "Hello world.",
			maxLen:   158,
			expected: "Hello world.",
		},
		{
			name:     "trailing spaces preserved",
			input:    "Hello world. ",
			maxLen:   158,
			expected: "Hello world. ",
		},
		{
			name:     "leading spaces preserved",
			input:    " hello",
			maxLen:   158,
			expected: " hello",
		},
		{
			name:     "control characters removed",
			input:    "a\tb\x01c",
			maxLen:   158,
			expected: "abc",
		},
		{
			name:     "newline becomes space",
			input:    "line1\nline2",
			maxLen:   158,
			expected: "line1 line2",
		},
		{
			name:     "url stripped",
			input:    "see https://t.co/abc123 now",
			maxLen:   158,
			expected: "see  now",
		},
		{
			name:     "invalid characters removed",
			input:    `a/b\c:d*e?f"g<h>i|j`,
			maxLen:   158,
			expected: "abcdefghij",
		},
		{
			name:     "truncated at byte budget",
			input:    "very long text that must be cut",
			maxLen:   8,
			expected: "very lon",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := WinFileNameWithMaxLenStable(tt.input, tt.maxLen)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestSafeDirName(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		// 移除URL并处理无效字符
		{input: "https://example.com/file?name=test", expected: ""},
		// 移除无效字符
		{input: "invalid|file?name", expected: "invalidfilename"},
		// 移除 \r 并将 \n 替换为空格
		{input: "filename_with\nnewlines\r", expected: "filename_with newlines"},
		// 处理组合情况
		{input: "https://example.com/path/file|name\nwith_invalid\rchars", expected: " with_invalidchars"},
		// 处理无效字符的组合
		{input: `file<name>:invalid|chars`, expected: "filenameinvalidchars"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := WinFileNameWithMaxLen(tt.input, DefaultMaxFileNameLen)
			assert.Equal(t, tt.expected, got)
		})
	}
}

// ==================== GetExtFromUrl 测试 ====================

func TestGetExtFromUrl(t *testing.T) {
	tests := []struct {
		name        string
		url         string
		expectedExt string
		expectError bool
	}{
		{
			name:        "有效URL带扩展名",
			url:         "http://example.com/file.jpg",
			expectedExt: ".jpg",
			expectError: false,
		},
		{
			name:        "多重扩展名",
			url:         "http://example.com/archive.tar.gz",
			expectedExt: ".gz",
			expectError: false,
		},
		{
			name:        "无扩展名",
			url:         "http://example.com/file",
			expectedExt: "",
			expectError: false,
		},
		{
			name:        "带查询参数的URL",
			url:         "http://example.com/file.jpg?version=1.2",
			expectedExt: ".jpg",
			expectError: false,
		},
		{
			name:        "无效URL格式",
			url:         "://invalid-url",
			expectedExt: "",
			expectError: true,
		},
		{
			name:        "路径结尾无扩展名",
			url:         "http://example.com/path/to/resource/",
			expectedExt: "",
			expectError: false,
		},
		{
			name:        "特殊字符和扩展名",
			url:         "http://example.com/file%20name.txt",
			expectedExt: ".txt",
			expectError: false,
		},
		{
			name:        "HTTPS URL",
			url:         "https://example.com/image.png",
			expectedExt: ".png",
			expectError: false,
		},
		{
			name:        "FTP URL",
			url:         "ftp://server.com/document.pdf",
			expectedExt: ".pdf",
			expectError: false,
		},
		{
			name:        "带锚点的URL",
			url:         "http://example.com/page.html#section",
			expectedExt: ".html",
			expectError: false,
		},
		{
			name:        "Twitter 变体后缀属于路径扩展名",
			url:         "https://pbs.twimg.com/media/ABC123.jpg:large",
			expectedExt: ".jpg:large",
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ext, err := GetExtFromUrl(tt.url)
			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedExt, ext)
			}
		})
	}
}

// ==================== Heap 测试 ====================

func TestHeap(t *testing.T) {
	t.Run("基本操作", func(t *testing.T) {
		heap := NewHeap(func(a, b int) bool { return a < b })
		nums := []int{1, 3, 0, 9, 2, 0, 1}
		wants := []int{0, 0, 1, 1, 2, 3, 9}

		for _, v := range nums {
			heap.Push(v)
		}

		assert.Equal(t, len(wants), heap.Size())

		for _, want := range wants {
			got, ok := heap.TryPop()
			require.True(t, ok)
			assert.Equal(t, want, got)
		}

		assert.True(t, heap.Empty())
	})

	t.Run("最大堆", func(t *testing.T) {
		heap := NewHeap(func(a, b int) bool { return a > b })
		nums := []int{1, 3, 0, 9, 2, 5, 7}
		wants := []int{9, 7, 5, 3, 2, 1, 0}

		for _, v := range nums {
			heap.Push(v)
		}

		for _, want := range wants {
			got, ok := heap.TryPop()
			require.True(t, ok)
			assert.Equal(t, want, got)
		}
	})

	t.Run("空堆操作", func(t *testing.T) {
		heap := NewHeap(func(a, b int) bool { return a < b })

		value, ok := heap.TryPeek()
		assert.False(t, ok)
		assert.Zero(t, value)

		value, ok = heap.TryPop()
		assert.False(t, ok)
		assert.Zero(t, value)
	})

	t.Run("安全访问", func(t *testing.T) {
		heap := NewHeap(func(a, b int) bool { return a < b })
		heap.Push(2)
		heap.Push(1)

		value, ok := heap.TryPeek()
		require.True(t, ok)
		assert.Equal(t, 1, value)
		assert.Equal(t, 2, heap.Size())

		value, ok = heap.TryPop()
		require.True(t, ok)
		assert.Equal(t, 1, value)
		assert.Equal(t, 1, heap.Size())
	})

	t.Run("拒绝空比较器", func(t *testing.T) {
		assert.PanicsWithValue(t, "heap comparator is nil", func() {
			NewHeap[int](nil)
		})
	})

	t.Run("并发安全", func(t *testing.T) {
		heap := NewHeap(func(a, b int) bool { return a < b })
		var wg sync.WaitGroup
		numGoroutines := 100
		numPushes := 100

		wg.Add(numGoroutines)
		for i := 0; i < numGoroutines; i++ {
			go func(id int) {
				defer wg.Done()
				for j := 0; j < numPushes; j++ {
					heap.Push(id*numPushes + j)
				}
			}(i)
		}
		wg.Wait()

		assert.Equal(t, numGoroutines*numPushes, heap.Size())

		// 验证堆的性质
		prev, ok := heap.TryPop()
		require.True(t, ok)
		for !heap.Empty() {
			curr, ok := heap.TryPop()
			require.True(t, ok)
			assert.LessOrEqual(t, prev, curr)
			prev = curr
		}
	})

	t.Run("字符串堆", func(t *testing.T) {
		heap := NewHeap(func(a, b string) bool { return a < b })
		words := []string{"cherry", "apple", "banana", "date"}
		wants := []string{"apple", "banana", "cherry", "date"}

		for _, w := range words {
			heap.Push(w)
		}

		for _, want := range wants {
			got, ok := heap.TryPop()
			require.True(t, ok)
			assert.Equal(t, want, got)
		}
	})

	t.Run("单元素堆", func(t *testing.T) {
		heap := NewHeap(func(a, b int) bool { return a < b })
		heap.Push(42)

		assert.Equal(t, 1, heap.Size())
		peeked, ok := heap.TryPeek()
		require.True(t, ok)
		assert.Equal(t, 42, peeked)
		popped, ok := heap.TryPop()
		require.True(t, ok)
		assert.Equal(t, 42, popped)
		assert.True(t, heap.Empty())
	})
}

// ==================== Link/Symlink 测试 ====================

func generateTemp(num int) ([]string, error) {
	temps := make([]string, 0, num)
	for i := 0; i < num; i++ {
		file, err := os.CreateTemp("", "")
		if err != nil {
			return nil, err
		}
		temps = append(temps, file.Name())
		file.Close()
	}
	return temps, nil
}

func generateTempDir(num int) ([]string, error) {
	temps := make([]string, 0, num)
	for i := 0; i < num; i++ {
		dir, err := os.MkdirTemp("", "")
		if err != nil {
			return nil, err
		}
		temps = append(temps, dir)
	}
	return temps, nil
}

func TestLink(t *testing.T) {
	// Windows可能需要管理员权限创建符号链接
	if runtime.GOOS == "windows" {
		t.Skip("Windows上创建符号链接需要特殊权限")
	}

	temps, err := generateTemp(100)
	require.NoError(t, err)
	defer func() {
		for _, f := range temps {
			os.Remove(f)
		}
	}()

	tempdirs, err := generateTempDir(20)
	require.NoError(t, err)
	defer func() {
		for _, d := range tempdirs {
			os.RemoveAll(d)
		}
	}()

	temps = append(temps, tempdirs...)

	wg := sync.WaitGroup{}
	tempDir, err := os.MkdirTemp("", "link_test")
	require.NoError(t, err)
	defer os.RemoveAll(tempDir)

	// 在临时文件夹中创建指向临时文件的符号链接
	for _, temp := range temps {
		wg.Add(1)
		go func(path string) {
			defer wg.Done()
			lnk := filepath.Join(tempDir, filepath.Base(path))
			err := os.Symlink(path, lnk)
			if err != nil {
				t.Errorf("创建符号链接失败: %v", err)
				return
			}

			target, err := os.Readlink(lnk)
			if err != nil {
				t.Errorf("读取符号链接失败: %v", err)
				return
			}
			if filepath.Clean(target) != filepath.Clean(path) {
				t.Errorf("%s -> %s, want %s", lnk, target, path)
			}
		}(temp)
	}

	wg.Wait()
}

// ==================== HTTP 工具测试 ====================

func TestCheckRespStatus(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		wantErr    bool
		errCode    int
	}{
		{
			name:       "成功响应 200",
			statusCode: 200,
			wantErr:    false,
		},
		{
			name:       "成功响应 201",
			statusCode: 201,
			wantErr:    false,
		},
		{
			name:       "成功响应 399",
			statusCode: 399,
			wantErr:    false,
		},
		{
			name:       "客户端错误 400",
			statusCode: 400,
			wantErr:    true,
			errCode:    400,
		},
		{
			name:       "未授权 401",
			statusCode: 401,
			wantErr:    true,
			errCode:    401,
		},
		{
			name:       "禁止访问 403",
			statusCode: 403,
			wantErr:    true,
			errCode:    403,
		},
		{
			name:       "未找到 404",
			statusCode: 404,
			wantErr:    true,
			errCode:    404,
		},
		{
			name:       "服务器错误 500",
			statusCode: 500,
			wantErr:    true,
			errCode:    500,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.statusCode)
				_, _ = w.Write([]byte(http.StatusText(tt.statusCode)))
			}))
			defer server.Close()

			// Bind Resty to the test server's client so this unit test does not
			// inherit proxy or transport state from the host environment.
			client := resty.NewWithClient(server.Client())
			resp, err := client.R().Get(server.URL)
			if err != nil {
				t.Fatalf("request failed: %v", err)
			}

			got := CheckRespStatus(resp)
			if tt.wantErr {
				var statusErr *HttpStatusError
				if !errors.As(got, &statusErr) {
					t.Fatalf("expected HttpStatusError, got %T: %v", got, got)
				}
				if statusErr.Code != tt.errCode {
					t.Errorf("expected status code %d, got %d", tt.errCode, statusErr.Code)
				}
			} else if got != nil {
				t.Errorf("expected nil error, got %v", got)
			}
		})
	}
}

func TestCheckRespStatus_NilResponse(t *testing.T) {
	var got error
	assert.NotPanics(t, func() {
		got = CheckRespStatus(nil)
	})
	assert.ErrorIs(t, got, ErrNilHTTPResponse)
}

func TestIsStatusCode(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		code     int
		expected bool
	}{
		{
			name:     "匹配的状态码",
			err:      &HttpStatusError{Code: 404, Msg: "Not Found"},
			code:     404,
			expected: true,
		},
		{
			name:     "不匹配的状态码",
			err:      &HttpStatusError{Code: 404, Msg: "Not Found"},
			code:     500,
			expected: false,
		},
		{
			name:     "nil错误",
			err:      nil,
			code:     404,
			expected: false,
		},
		{
			name:     "非HttpStatusError类型",
			err:      fmt.Errorf("some error"),
			code:     404,
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := IsStatusCode(tt.err, tt.code)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestHttpStatusError_Error(t *testing.T) {
	t.Run("plain message", func(t *testing.T) {
		err := &HttpStatusError{Code: 404, Msg: "Not Found"}
		assert.Equal(t, "HTTP Error: 404 Not Found", err.Error())
	})

	t.Run("empty message omits trailing space", func(t *testing.T) {
		err := &HttpStatusError{Code: 429, Msg: "   \n\t "}
		assert.Equal(t, "HTTP Error: 429", err.Error())
	})

	t.Run("cloudflare 1015 HTML summarizes key fields", func(t *testing.T) {
		body := `<!doctype html>
<!--[if lt IE 7]> <html class="no-js ie6 oldie" lang="en-US"> <![endif]-->
<!--[if IE 7]>    <html class="no-js ie7 oldie" lang="en-US"> <![endif]-->
<!--[if IE 8]>    <html class="no-js ie8 oldie" lang="en-US"> <![endif]-->
<!--[if gt IE 8]><!-->
<html class="no-js" lang="en-US">
    <!--<![endif]-->
    <head>
        <title>Access denied | x.com used Cloudflare to restrict access | x.com | Cloudflare</title>
        <script>console.log("ignore me");</script>
    </head>
    <body>
        <h1><span>Error</span> <span>1015</span></h1>
        <span>Ray ID: <strong>a7152bc25b2795ba</strong></span>
    </body>
</html>`
		err := &HttpStatusError{Code: 429, Msg: body}
		got := err.Error()
		assert.Equal(t, "HTTP Error: 429 [HTML] Access denied | x.com used Cloudflare to restrict access | x.com | Cloudflare - Error 1015 (Ray ID: a7152bc25b2795ba)", got)
		assert.NotContains(t, got, "\n")
		assert.NotContains(t, got, "<!--[if")
		assert.NotContains(t, got, "<title>")
	})
}

func TestSummarizeHTTPBody(t *testing.T) {
	t.Run("deduplicates identical title and heading", func(t *testing.T) {
		body := `<html><head><title>502 Bad Gateway</title></head><body><h1>502 Bad Gateway</h1></body></html>`
		assert.Equal(t, "[HTML] 502 Bad Gateway", SummarizeHTTPBody(body, 256))
	})

	t.Run("strips script style and tags when title and heading are absent", func(t *testing.T) {
		body := "\ufeff" + `<!doctype html><html><head><style>.a{color:red}</style><script>alert(1)</script></head><body><!-- note --><p>Service &amp; API   unavailable</p></body></html>`
		assert.Equal(t, "[HTML] Service & API unavailable", SummarizeHTTPBody(body, 256))
	})

	t.Run("does not misclassify JSON containing HTML tags", func(t *testing.T) {
		body := "{\n  \"errors\": [{\"message\": \"<title>not html</title>\"}]\n}"
		got := SummarizeHTTPBody(body, 256)
		assert.Equal(t, `{ "errors": [{"message": "<title>not html</title>"}] }`, got)
		assert.False(t, strings.HasPrefix(got, "[HTML]"))
	})

	t.Run("collapses whitespace and truncates multi-byte UTF-8 by rune", func(t *testing.T) {
		body := "错误第一行\n  第二行\t" + strings.Repeat("限流测试", 80)
		got := SummarizeHTTPBody(body, 20)
		assert.True(t, utf8.ValidString(got))
		assert.NotContains(t, got, "\n")
		assert.True(t, strings.HasSuffix(got, "...(truncated)"))
		prefix := strings.TrimSuffix(got, "...(truncated)")
		assert.Equal(t, 20, utf8.RuneCountInString(prefix))
	})

	t.Run("preserves Cloudflare Ray ID when HTML summary exceeds maxRunes", func(t *testing.T) {
		body := `<html><head><title>` + strings.Repeat("Access denied ", 20) + `</title></head><body><h1>Error 1015</h1><p>Ray ID: a7152bc25b2795ba</p></body></html>`
		got := SummarizeHTTPBody(body, 80)
		assert.True(t, strings.HasPrefix(got, "[HTML] "))
		assert.Contains(t, got, "...(truncated)")
		assert.True(t, strings.HasSuffix(got, " (Ray ID: a7152bc25b2795ba)"))
	})
}

func TestStripAvatarSuffix(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "_normal后缀",
			input:    "https://example.com/avatar_normal.jpg",
			expected: "https://example.com/avatar.jpg",
		},
		{
			name:     "_bigger后缀",
			input:    "https://example.com/avatar_bigger.png",
			expected: "https://example.com/avatar.png",
		},
		{
			name:     "_mini后缀",
			input:    "https://example.com/avatar_mini.gif",
			expected: "https://example.com/avatar.gif",
		},
		{
			name:     "无后缀",
			input:    "https://example.com/avatar.jpg",
			expected: "https://example.com/avatar.jpg",
		},
		{
			name:     "保留查询参数",
			input:    "https://example.com/avatar_normal.jpg?format=jpg&name=small",
			expected: "https://example.com/avatar.jpg?format=jpg&name=small",
		},
		{
			name:     "空字符串",
			input:    "",
			expected: "",
		},
		{
			name:     "不修改中间路径段",
			input:    "https://example.com/path_normal/avatar.jpg",
			expected: "https://example.com/path_normal/avatar.jpg",
		},
		{
			name:     "不修改非文件名位置的后缀文本",
			input:    "https://example.com/avatar_normal_bigger_mini.jpg",
			expected: "https://example.com/avatar_normal_bigger.jpg",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := StripAvatarSuffix(tt.input)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestEnsurePhotoHighQuality(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "twimg无查询参数",
			input:    "https://pbs.twimg.com/media/image.jpg",
			expected: "https://pbs.twimg.com/media/image.jpg?name=4096x4096",
		},
		{
			name:     "twimg保留已有format参数",
			input:    "https://pbs.twimg.com/media/image?format=jpg",
			expected: "https://pbs.twimg.com/media/image?format=jpg&name=4096x4096",
		},
		{
			name:     "twimg覆盖已有name参数",
			input:    "https://pbs.twimg.com/media/image?format=jpg&name=large",
			expected: "https://pbs.twimg.com/media/image?format=jpg&name=4096x4096",
		},
		{
			name:     "twimg保留orig质量",
			input:    "https://pbs.twimg.com/media/image?name=orig&format=jpg",
			expected: "https://pbs.twimg.com/media/image?name=orig&format=jpg",
		},
		{
			name:     "twimg保留4096质量",
			input:    "https://pbs.twimg.com/media/image?format=jpg&name=4096x4096",
			expected: "https://pbs.twimg.com/media/image?format=jpg&name=4096x4096",
		},
		{
			name:     "twimg主机匹配忽略大小写和尾点",
			input:    "https://PBS.TWIMG.COM./media/image.jpg",
			expected: "https://PBS.TWIMG.COM./media/image.jpg?name=4096x4096",
		},
		{
			name:     "非twimg不修改",
			input:    "https://example.com/media/image.jpg",
			expected: "https://example.com/media/image.jpg",
		},
		{
			name:     "主机名仅包含twimg不修改",
			input:    "https://notwimg.com/media/image.jpg",
			expected: "https://notwimg.com/media/image.jpg",
		},
		{
			name:     "twimg伪后缀主机不修改",
			input:    "https://pbs.twimg.com.example.com/media/image.jpg",
			expected: "https://pbs.twimg.com.example.com/media/image.jpg",
		},
		{
			name:     "video.twimg.com不修改",
			input:    "https://video.twimg.com/ext_tw_video/123/pu/vid/720x720/video.mp4",
			expected: "https://video.twimg.com/ext_tw_video/123/pu/vid/720x720/video.mp4",
		},
		{
			name:     "tweet_video不修改",
			input:    "https://pbs.twimg.com/tweet_video/video.mp4",
			expected: "https://pbs.twimg.com/tweet_video/video.mp4",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, EnsurePhotoHighQuality(tt.input))
		})
	}
}

// ==================== ExtractIDs 测试 ====================

type testUser struct {
	ID   uint64
	Name string
}

func TestExtractIDs(t *testing.T) {
	tests := []struct {
		name     string
		users    []testUser
		expected []uint64
	}{
		{
			name:     "正常提取",
			users:    []testUser{{ID: 1, Name: "Alice"}, {ID: 2, Name: "Bob"}, {ID: 3, Name: "Charlie"}},
			expected: []uint64{1, 2, 3},
		},
		{
			name:     "空切片",
			users:    []testUser{},
			expected: nil,
		},
		{
			name:     "nil切片",
			users:    nil,
			expected: nil,
		},
		{
			name:     "单个元素",
			users:    []testUser{{ID: 42, Name: "Solo"}},
			expected: []uint64{42},
		},
		{
			name:     "大ID值",
			users:    []testUser{{ID: 18446744073709551615, Name: "Max"}},
			expected: []uint64{18446744073709551615},
		},
	}

	extractor := func(u testUser) uint64 { return u.ID }

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ExtractIDs(tt.users, extractor)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestExtractIDs_RejectsNilExtractor(t *testing.T) {
	assert.PanicsWithValue(t, "user ID extractor is nil", func() {
		ExtractIDs([]testUser{{ID: 1}}, nil)
	})
}

func TestExtractIDs_WithDifferentTypes(t *testing.T) {
	type anotherUser struct {
		UserID uint64
		Email  string
	}

	users := []anotherUser{
		{UserID: 100, Email: "a@example.com"},
		{UserID: 200, Email: "b@example.com"},
	}

	extractor := func(u anotherUser) uint64 { return u.UserID }
	result := ExtractIDs(users, extractor)

	assert.Equal(t, []uint64{100, 200}, result)
}

// ==================== RecoverWithLog 测试 ====================

func TestRecoverWithLog(t *testing.T) {
	t.Run("恢复panic", func(t *testing.T) {
		// RecoverWithLog 会捕获panic并记录日志，不会重新抛出
		// 测试验证函数正常结束没有panic传出
		var logBuf bytes.Buffer
		originalOut := log.StandardLogger().Out
		log.SetOutput(&logBuf)
		t.Cleanup(func() {
			log.SetOutput(originalOut)
		})

		executed := true
		func() {
			defer RecoverWithLog("test")
			panic("test panic")
		}()
		// 如果能执行到这里，说明panic被恢复了
		assert.True(t, executed)
		assert.Contains(t, logBuf.String(), "[recovery] Panic recovered in test: test panic")
		assert.Contains(t, logBuf.String(), "goroutine ")
	})

	t.Run("无panic", func(t *testing.T) {
		var executed bool
		func() {
			defer func() {
				RecoverWithLog("test")
				executed = true
			}()
			// 正常执行，不panic
		}()
		assert.True(t, executed)
	})
}

// ==================== TimeRange 测试 ====================

func TestTimeRange(t *testing.T) {
	t.Run("基本创建", func(t *testing.T) {
		min := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
		max := time.Date(2024, 12, 31, 23, 59, 59, 0, time.UTC)

		tr := TimeRange{Min: min, Max: max}

		assert.Equal(t, min, tr.Min)
		assert.Equal(t, max, tr.Max)
	})

	t.Run("零值", func(t *testing.T) {
		var tr TimeRange

		assert.True(t, tr.Min.IsZero())
		assert.True(t, tr.Max.IsZero())
	})

	t.Run("相同时间", func(t *testing.T) {
		now := time.Now()
		tr := TimeRange{Min: now, Max: now}

		assert.Equal(t, tr.Min, tr.Max)
	})
}

// ==================== 性能测试 ====================

func BenchmarkUniquePath(b *testing.B) {
	tempDir, _ := os.MkdirTemp("", "bench")
	defer os.RemoveAll(tempDir)

	basePath := filepath.Join(tempDir, "testfile.txt")
	f, _ := os.Create(basePath)
	f.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		UniquePath(basePath)
	}
}

func BenchmarkWinFileNameWithMaxLen(b *testing.B) {
	input := "https://example.com/path/file|name\nwith_invalid\rchars"

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		WinFileNameWithMaxLen(input, DefaultMaxFileNameLen)
	}
}

func BenchmarkHeapPush(b *testing.B) {
	heap := NewHeap(func(a, b int) bool { return a < b })

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		heap.Push(i)
	}
}

func BenchmarkHeapPop(b *testing.B) {
	heap := NewHeap(func(a, b int) bool { return a < b })
	for i := 0; i < 10000; i++ {
		heap.Push(i)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if heap.Empty() {
			b.StopTimer()
			for j := 0; j < 10000; j++ {
				heap.Push(j)
			}
			b.StartTimer()
		}
		heap.TryPop()
	}
}

func BenchmarkPathExists(b *testing.B) {
	tempDir, _ := os.MkdirTemp("", "bench")
	defer os.RemoveAll(tempDir)

	f, _ := os.CreateTemp(tempDir, "exist_*.txt")
	f.Close()
	path := f.Name()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		PathExists(path)
	}
}

func TestTruncateUTF8(t *testing.T) {
	tests := []struct {
		name     string
		value    string
		maxLen   int
		expected string
	}{
		{name: "non-positive maxLen yields empty", value: "abc", maxLen: 0, expected: ""},
		{name: "negative maxLen yields empty (no panic)", value: "abc", maxLen: -1, expected: ""},
		{name: "short value preserved", value: "abc", maxLen: 10, expected: "abc"},
		{name: "exact fit", value: "abc", maxLen: 3, expected: "abc"},
		{name: "byte truncation without rune split", value: "a🎉b", maxLen: 4, expected: "a"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, TruncateUTF8(tt.value, tt.maxLen))
		})
	}
}
