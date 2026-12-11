package mcpserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type recordingDocumentUpload struct {
	interfaces.KnowledgeService
	calls    int
	kbID     string
	fileName string
	channel  string
	content  []byte
}

func (s *recordingDocumentUpload) CreateKnowledgeFromFile(
	_ context.Context, kbID string, file *multipart.FileHeader, _ map[string]string, _ *bool,
	_ string, _ []string, channel string, _ *types.KnowledgeProcessOverrides,
) (*types.Knowledge, error) {
	f, err := file.Open()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	s.content, err = io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	s.calls++
	s.kbID = kbID
	s.fileName = file.Filename
	s.channel = channel
	doc := &types.Knowledge{ID: "uploaded-doc", FileName: file.Filename, ParseStatus: "pending"}
	if s.calls > 1 {
		return doc, types.NewDuplicateFileError(doc)
	}
	return doc, nil
}

func newDocumentUploadEngine(t *testing.T, service interfaces.KnowledgeService) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	ep := &types.MCPEndpoint{
		ID: "ep-1", TenantID: 1, Enabled: true, RateLimitPerMinute: 100,
		Tools:            types.StringArray{types.MCPEndpointToolUploadDocument},
		KnowledgeBaseIDs: types.StringArray{"kb-1"},
	}
	kbs := &stubKBService{kbs: map[string]*types.KnowledgeBase{
		"kb-1": {ID: "kb-1", TenantID: 1, Name: "Product Docs"},
		"kb-2": {ID: "kb-2", TenantID: 1, Name: "Other Docs"},
	}}
	srv := NewServer(kbs, service, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	r := gin.New()
	handler := srv.Handler()
	r.POST("/mcp/:endpoint_id", func(c *gin.Context) {
		handler.ServeHTTP(c.Writer, c.Request.WithContext(mcpCallContext(ep.TenantID, ep)))
	})
	return r
}

func TestUploadDocumentPassesOriginalFileToIngestion(t *testing.T) {
	t.Setenv("MAX_FILE_SIZE_MB", "1")
	// Exactly at the configured raw-file limit, with binary data that would
	// be changed by a conversion through text.
	content := bytes.Repeat([]byte{0x00, 0xff, 0xd8, 0x0a}, (1<<20)/4)
	recorder := &recordingDocumentUpload{}
	r := newDocumentUploadEngine(t, recorder)
	args := map[string]any{
		"knowledge_base_id": "Product Docs",
		"file_name":         "产品图片.jpg",
		"content_base64":    base64.StdEncoding.EncodeToString(content),
	}
	for _, duplicate := range []bool{false, true} {
		reply := rpc(t, r, "tools/call", map[string]any{
			"name": types.MCPEndpointToolUploadDocument, "arguments": args,
		})
		require.NotContains(t, reply, "error")
		result := reply["result"].(map[string]any)
		require.NotEqual(t, true, result["isError"])
		structured := result["structuredContent"].(map[string]any)
		doc := structured["document"].(map[string]any)
		require.Equal(t, "uploaded-doc", doc["id"])
		require.Equal(t, "pending", doc["parse_status"])
		require.Equal(t, duplicate, structured["already_exists"])
	}
	require.Equal(t, "kb-1", recorder.kbID)
	require.Equal(t, "产品图片.jpg", recorder.fileName)
	require.Equal(t, "mcp", recorder.channel)
	require.True(t, bytes.Equal(content, recorder.content))
}

func TestUploadDocumentRejectsInvalidOrOutOfScopeFiles(t *testing.T) {
	t.Setenv("MAX_FILE_SIZE_MB", "1")
	recorder := &recordingDocumentUpload{}
	r := newDocumentUploadEngine(t, recorder)
	for _, tc := range []struct {
		name, kb, file, encoded, want string
	}{
		{"blank knowledge base", " ", "notes.txt", "SGVsbG8=", "knowledge_base_id is required"},
		{"outside endpoint scope", "kb-2", "notes.txt", "SGVsbG8=", "outside"},
		{"path instead of filename", "kb-1", `C:\notes.txt`, "SGVsbG8=", "without a directory path"},
		{"unsupported extension", "kb-1", "diagram.svg", "SGVsbG8=", "unsupported file type"},
		{"invalid base64", "kb-1", "notes.txt", "!!!!", "valid standard base64"},
		{"empty file", "kb-1", "notes.txt", "\n", "uploaded file is empty"},
		{"malformed JSON", "kb-1", "data.json", "ew==", "invalid uploaded file"},
		{"above decoded size limit", "kb-1", "notes.txt", base64.StdEncoding.EncodeToString(make([]byte, (1<<20)+1)), "file exceeds the 1 MiB upload limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := rpc(t, r, "tools/call", map[string]any{
				"name": types.MCPEndpointToolUploadDocument,
				"arguments": map[string]any{
					"knowledge_base_id": tc.kb, "file_name": tc.file, "content_base64": tc.encoded,
				},
			})
			result := reply["result"].(map[string]any)
			require.Equal(t, true, result["isError"])
			first := result["content"].([]any)[0].(map[string]any)
			require.Contains(t, first["text"], tc.want)
		})
	}
	require.Zero(t, recorder.calls)
}

func TestUploadDocumentMustBeEnabledIndividually(t *testing.T) {
	ep := &types.MCPEndpoint{
		ID: "ep-1", TenantID: 1, Enabled: true, RateLimitPerMinute: 100,
		Tools: types.StringArray{types.MCPEndpointToolAddDocument},
	}
	r := newTestEngine(t, ep)
	require.NotContains(t, toolNames(t, rpc(t, r, "tools/list", map[string]any{})), types.MCPEndpointToolUploadDocument)
	reply := rpc(t, r, "tools/call", map[string]any{
		"name": types.MCPEndpointToolUploadDocument, "arguments": map[string]any{},
	})
	require.Contains(t, reply, "error")
	require.NotContains(t, reply, "result")
}

func TestMCPRequestBodyLimit(t *testing.T) {
	t.Setenv("MAX_FILE_SIZE_MB", "1")
	r := newTestEngine(t, nil)
	for _, knownLength := range []bool{true, false} {
		req := httptest.NewRequest(http.MethodPost, "/mcp/ep-1", strings.NewReader(strings.Repeat(" ", 3<<20)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if !knownLength {
			req.ContentLength = -1
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if knownLength {
			require.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
		} else {
			require.Contains(t, w.Body.String(), "request body too large")
		}
	}
}
