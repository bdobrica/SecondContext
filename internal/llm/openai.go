package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/bdobrica/SecondContext/internal/config"
)

const MaxOpenAIResponseBodyBytes = 8 << 20

type OpenAIClient struct {
	baseURL      string
	apiKey       string
	httpClient   *http.Client
	streamClient *http.Client
}

type openAIChatCompletionsRequest struct {
	Model    string    `json:"model"`
	Messages []Message `json:"messages"`
	Stream   bool      `json:"stream"`
}

type openAIChatCompletionsResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
}

type openAIEmbeddingsRequest struct {
	Model string `json:"model"`
	Input string `json:"input"`
}

type openAIEmbeddingsResponse struct {
	Data []struct {
		Embedding []float64 `json:"embedding"`
	} `json:"data"`
	Usage struct {
		PromptTokens int `json:"prompt_tokens"`
		TotalTokens  int `json:"total_tokens"`
	} `json:"usage"`
}

func NewOpenAIClient(cfg config.OpenAIConfig) *OpenAIClient {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	streamTransport := transport.Clone()
	if cfg.RequestTimeout > 0 {
		streamTransport.ResponseHeaderTimeout = cfg.RequestTimeout
	}
	refuseRedirect := func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &OpenAIClient{
		baseURL: strings.TrimRight(cfg.BaseURL, "/"),
		apiKey:  strings.TrimSpace(cfg.APIKey),
		httpClient: &http.Client{
			Timeout:       cfg.RequestTimeout,
			Transport:     transport,
			CheckRedirect: refuseRedirect,
		},
		streamClient: &http.Client{
			Timeout:       0,
			Transport:     streamTransport,
			CheckRedirect: refuseRedirect,
		},
	}
}

func (c *OpenAIClient) Generate(ctx context.Context, request GenerateRequest) (GenerateResponse, error) {
	if c.apiKey == "" {
		return GenerateResponse{}, &Error{
			StatusCode: http.StatusBadGateway,
			Message:    "OPENAI_API_KEY is not configured",
			Type:       "upstream_auth_error",
			Code:       "missing_api_key",
		}
	}

	body, err := json.Marshal(openAIChatCompletionsRequest{
		Model:    request.Model,
		Messages: request.Messages,
		Stream:   false,
	})
	if err != nil {
		return GenerateResponse{}, err
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return GenerateResponse{}, err
	}
	httpRequest.Header.Set("Authorization", "Bearer "+c.apiKey)
	httpRequest.Header.Set("Content-Type", "application/json")

	httpResponse, err := c.httpClient.Do(httpRequest)
	if err != nil {
		return GenerateResponse{}, err
	}
	defer httpResponse.Body.Close()

	payload, err := readLimitedResponse(httpResponse.Body)
	if err != nil {
		return GenerateResponse{}, err
	}

	if httpResponse.StatusCode >= http.StatusBadRequest {
		return GenerateResponse{}, &Error{
			StatusCode: http.StatusBadGateway,
			Message:    fmt.Sprintf("upstream returned status %d", httpResponse.StatusCode),
			Type:       "upstream_error",
			Code:       "http_error",
		}
	}

	var response openAIChatCompletionsResponse
	if err := json.Unmarshal(payload, &response); err != nil {
		return GenerateResponse{}, err
	}
	if len(response.Choices) == 0 {
		return GenerateResponse{}, &Error{
			StatusCode: http.StatusBadGateway,
			Message:    "upstream returned no choices",
			Type:       "upstream_error",
			Code:       "empty_choices",
		}
	}

	return GenerateResponse{
		ID:         response.ID,
		Model:      response.Model,
		OutputText: strings.TrimSpace(response.Choices[0].Message.Content),
		Usage: Usage{
			InputTokens:  response.Usage.PromptTokens,
			OutputTokens: response.Usage.CompletionTokens,
			TotalTokens:  response.Usage.TotalTokens,
		},
	}, nil
}

func (c *OpenAIClient) Embed(ctx context.Context, request EmbedRequest) (EmbedResponse, error) {
	if c.apiKey == "" {
		return EmbedResponse{}, &Error{
			StatusCode: http.StatusBadGateway,
			Message:    "OPENAI_API_KEY is not configured",
			Type:       "upstream_auth_error",
			Code:       "missing_api_key",
		}
	}

	body, err := json.Marshal(openAIEmbeddingsRequest{
		Model: request.Model,
		Input: request.Input,
	})
	if err != nil {
		return EmbedResponse{}, err
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/embeddings", bytes.NewReader(body))
	if err != nil {
		return EmbedResponse{}, err
	}
	httpRequest.Header.Set("Authorization", "Bearer "+c.apiKey)
	httpRequest.Header.Set("Content-Type", "application/json")

	httpResponse, err := c.httpClient.Do(httpRequest)
	if err != nil {
		return EmbedResponse{}, err
	}
	defer httpResponse.Body.Close()

	payload, err := readLimitedResponse(httpResponse.Body)
	if err != nil {
		return EmbedResponse{}, err
	}

	if httpResponse.StatusCode >= http.StatusBadRequest {
		return EmbedResponse{}, &Error{
			StatusCode: http.StatusBadGateway,
			Message:    fmt.Sprintf("upstream returned status %d", httpResponse.StatusCode),
			Type:       "upstream_error",
			Code:       "http_error",
		}
	}

	var response openAIEmbeddingsResponse
	if err := json.Unmarshal(payload, &response); err != nil {
		return EmbedResponse{}, err
	}
	if len(response.Data) == 0 || len(response.Data[0].Embedding) == 0 {
		return EmbedResponse{}, &Error{
			StatusCode: http.StatusBadGateway,
			Message:    "upstream returned no embeddings",
			Type:       "upstream_error",
			Code:       "empty_embedding",
		}
	}

	return EmbedResponse{
		Vector: response.Data[0].Embedding,
		Usage: Usage{
			InputTokens: response.Usage.PromptTokens,
			TotalTokens: response.Usage.TotalTokens,
		},
	}, nil
}

func readLimitedResponse(reader io.Reader) ([]byte, error) {
	payload, err := io.ReadAll(io.LimitReader(reader, MaxOpenAIResponseBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(payload) > MaxOpenAIResponseBodyBytes {
		return nil, &Error{
			StatusCode: http.StatusBadGateway,
			Message:    "upstream response exceeded size limit",
			Type:       "upstream_error",
			Code:       "response_too_large",
		}
	}
	return payload, nil
}
