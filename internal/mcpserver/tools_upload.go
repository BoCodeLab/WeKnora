package mcpserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"mime/multipart"
	"path"
	"strings"

	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/mark3labs/mcp-go/mcp"
)

func uploadDocumentTool() mcp.Tool {
	return mcp.NewTool(types.MCPEndpointToolUploadDocument,
		mcp.WithDescription("Upload a local file to a knowledge base. The client reads the file and sends its bytes as "+
			"base64. Uses the same file types and size limit as a web upload. Returns the document id and parse status."),
		mcp.WithString("knowledge_base_id", mcp.Required(), mcp.Description("Knowledge base id or exact name")),
		mcp.WithString("file_name", mcp.Required(), mcp.Description("File name with extension, without a directory path")),
		mcp.WithString("content_base64", mcp.Required(), mcp.Description("Standard base64 of the file bytes, without a data URI prefix")),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(true),
	)
}

func (s *Server) handleUploadDocument(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	ep, err := endpointFromContext(ctx)
	if err != nil {
		return mcp.NewToolResultError("unauthorized"), nil
	}
	selector, err := req.RequireString("knowledge_base_id")
	if err != nil || strings.TrimSpace(selector) == "" {
		return mcp.NewToolResultError("knowledge_base_id is required"), nil
	}
	fileName := strings.TrimSpace(req.GetString("file_name", ""))
	if fileName == "" || strings.ContainsAny(fileName, "/\\:\r\n\x00") {
		return mcp.NewToolResultError("file_name must be a file name without a directory path"), nil
	}
	if !utils.IsSupportedImportExtension(path.Ext(fileName)) {
		return mcp.NewToolResultError("unsupported file type"), nil
	}
	encoded := req.GetString("content_base64", "")
	if encoded == "" {
		return mcp.NewToolResultError("content_base64 is required"), nil
	}
	maxFileSize := utils.GetMaxFileSize()
	if len(encoded) > base64.StdEncoding.EncodedLen(int(maxFileSize)) {
		return mcp.NewToolResultErrorf("file exceeds the %d MiB upload limit", maxFileSize>>20), nil
	}

	kb, ctx, err := s.writableIngestTarget(ctx, ep, selector)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	form, err := readUploadForm(fileName, base64.NewDecoder(base64.StdEncoding.Strict(), strings.NewReader(encoded)))
	if err != nil {
		var invalidBase64 base64.CorruptInputError
		if errors.As(err, &invalidBase64) || errors.Is(err, io.ErrUnexpectedEOF) {
			return mcp.NewToolResultError("content_base64 must contain valid standard base64"), nil
		}
		return mcp.NewToolResultError("failed to read uploaded file"), nil
	}
	defer form.RemoveAll()
	files := form.File["file"]
	if len(files) != 1 || files[0].Size == 0 {
		return mcp.NewToolResultError("uploaded file is empty"), nil
	}
	file := files[0]
	if file.Size > maxFileSize {
		return mcp.NewToolResultErrorf("file exceeds the %d MiB upload limit", maxFileSize>>20), nil
	}
	if err := service.ValidateJSONUploadContent(fileName, file); err != nil {
		return mcp.NewToolResultErrorFromErr("invalid uploaded file", err), nil
	}

	document, err := s.knowledgeService.CreateKnowledgeFromFile(ctx, kb.ID, file, nil, nil, "", nil, askChannel, nil)
	duplicate := false
	if err != nil {
		var duplicateErr *types.DuplicateKnowledgeError
		if !errors.As(err, &duplicateErr) || duplicateErr.Knowledge == nil {
			return mcp.NewToolResultErrorFromErr("failed to upload document", err), nil
		}
		document = duplicateErr.Knowledge
		duplicate = true
	}
	return jsonResult(map[string]any{
		"knowledge_base_id": kb.ID,
		"document":          summarizeKnowledge(document),
		"already_exists":    duplicate,
		"note":              "Indexing runs asynchronously. The document becomes searchable once parse_status is completed.",
	})
}

// readUploadForm adapts a byte stream to the ingestion service's FileHeader.
// Only the multipart headers are built in memory here. ReadForm spills larger
// decoded files to disk, so callers must remove the form after ingestion.
func readUploadForm(fileName string, data io.Reader) (*multipart.Form, error) {
	var envelope bytes.Buffer
	writer := multipart.NewWriter(&envelope)
	if _, err := writer.CreateFormFile("file", fileName); err != nil {
		return nil, err
	}
	dataStart := envelope.Len()
	if err := writer.Close(); err != nil {
		return nil, err
	}
	header, trailer := envelope.Bytes()[:dataStart], envelope.Bytes()[dataStart:]
	body := io.MultiReader(bytes.NewReader(header), data, bytes.NewReader(trailer))
	return multipart.NewReader(body, writer.Boundary()).ReadForm(8 << 20)
}
