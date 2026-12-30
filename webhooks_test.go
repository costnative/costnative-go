package costnative

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"
)

// webhookVectors is testdata/webhook-vectors.json, which the Python and TypeScript clients and
// the n8n trigger verify too. A case's secret is SecretPrefix and Secret joined, as the file never
// holds a whole whsec_ secret (its _comment says why).
type webhookVectors struct {
	ToleranceSeconds int `json:"toleranceSeconds"`
	Cases            []struct {
		Name         string            `json:"name"`
		SecretPrefix string            `json:"secretPrefix"`
		Secret       string            `json:"secret"`
		Body         string            `json:"body"`
		Headers      map[string]string `json:"headers"`
		Now          int64             `json:"now"`
		Valid        bool              `json:"valid"`
		Error        string            `json:"error"`
	} `json:"cases"`
}

// testWebhookSecret is joined from two halves for the reason the vectors' secrets are.
const testWebhookSecret = webhookSecretPrefix + "AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA="

func readWebhookVectors(t *testing.T) webhookVectors {
	t.Helper()
	raw, err := os.ReadFile("testdata/webhook-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors webhookVectors
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	for i := range vectors.Cases {
		vectors.Cases[i].Secret = vectors.Cases[i].SecretPrefix + vectors.Cases[i].Secret
	}
	return vectors
}

func TestVerifyWebhook_SharedVectors_AcceptOrRefuseEachAsStated(t *testing.T) {
	vectors := readWebhookVectors(t)
	if time.Duration(vectors.ToleranceSeconds)*time.Second != WebhookTolerance {
		t.Fatalf("the vectors assume a %ds tolerance, WebhookTolerance is %s", vectors.ToleranceSeconds, WebhookTolerance)
	}
	for _, c := range vectors.Cases {
		t.Run(c.Name, func(t *testing.T) {
			header := http.Header{}
			for name, value := range c.Headers {
				header.Set(name, value)
			}
			event, err := VerifyWebhookAt([]byte(c.Body), header, c.Secret, time.Unix(c.Now, 0))
			if c.Valid {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				if event == nil {
					t.Fatal("no event returned")
				}
				return
			}
			var refused *WebhookVerificationError
			if !errors.As(err, &refused) {
				t.Fatalf("want %s, got %v", c.Error, err)
			}
			if refused.Code != c.Error {
				t.Fatalf("want %s, got %s (%v)", c.Error, refused.Code, err)
			}
		})
	}
}

func TestVerifyWebhook_ADelivery_ReturnsItsTypedEnvelope(t *testing.T) {
	for _, c := range readWebhookVectors(t).Cases {
		if c.Name != "a secret in the library form, keyed by its decoded bytes" {
			continue
		}
		header := http.Header{}
		for name, value := range c.Headers {
			header.Set(name, value)
		}
		event, err := VerifyWebhookAt([]byte(c.Body), header, c.Secret, time.Unix(c.Now, 0))
		if err != nil {
			t.Fatal(err)
		}
		var data struct {
			BudgetID string `json:"budgetId"`
		}
		if err := json.Unmarshal(event.Data, &data); err != nil {
			t.Fatal(err)
		}
		if event.Type != "budget_alert" || event.SchemaVersion != 1 || event.NotificationChannelID != "app_3hT8kQ2mN5pR7vX9zB1cD4" ||
			event.DeliveryID == nil || *event.DeliveryID != c.Headers["webhook-id"] ||
			event.OccurredAt.IsZero() || data.BudgetID != "bud_7Lm2Qx9Rt4Vw6Yz8Ab1Cd3" {
			t.Fatalf("envelope not read: %+v", event)
		}
		return
	}
	t.Fatal("the vector is missing")
}

func TestVerifyWebhook_ASignedBodyThatIsNoEvent_IsRefused(t *testing.T) {
	body := []byte("[]")
	_, err := VerifyWebhookAt(body, signedHeader(body), testWebhookSecret, signedAt)
	var refused *WebhookVerificationError
	if !errors.As(err, &refused) || refused.Code != WebhookErrorInvalidBody {
		t.Fatalf("want invalid_body, got %v", err)
	}
}

func TestVerifyWebhook_AnEventWithLinks_ReturnsThem(t *testing.T) {
	body := []byte(`{"type":"budget_alert","isTest":true,"data":{},"links":{"console":"https://app.costnative.com/budgets/bud_1","api":"https://api.costnative.com/v1/budgets/bud_1"}}`)
	event, err := VerifyWebhookAt(body, signedHeader(body), testWebhookSecret, signedAt)
	if err != nil {
		t.Fatal(err)
	}
	if event.Links.Console != "https://app.costnative.com/budgets/bud_1" ||
		event.Links.API == nil || *event.Links.API != "https://api.costnative.com/v1/budgets/bud_1" {
		t.Fatalf("links not read: %+v", event.Links)
	}
	if !event.IsTest {
		t.Fatal("a test send read as a delivery")
	}
}

func TestVerifyWebhook_AnEventDelivery_ReturnsItsEventID(t *testing.T) {
	body := []byte(`{"type":"budget_alert","deliveryId":"delivery-1","eventId":"evt_fioMX0Gdg0um4nHE2LMPlQ","data":{}}`)
	event, err := VerifyWebhookAt(body, signedHeader(body), testWebhookSecret, signedAt)
	if err != nil {
		t.Fatal(err)
	}
	if event.EventID == nil || *event.EventID != "evt_fioMX0Gdg0um4nHE2LMPlQ" {
		t.Fatalf("event id not read: %v", event.EventID)
	}
}

func TestVerifyWebhook_ATestSend_HasANilEventID(t *testing.T) {
	body := []byte(`{"type":"channel_test","deliveryId":null,"eventId":null,"isTest":true,"data":{}}`)
	event, err := VerifyWebhookAt(body, signedHeader(body), testWebhookSecret, signedAt)
	if err != nil {
		t.Fatal(err)
	}
	if event.EventID != nil {
		t.Fatalf("a test send names no event, got %q", *event.EventID)
	}
}

func TestVerifyWebhook_AnEventWhoseObjectNoRouteReads_HasANilAPILink(t *testing.T) {
	body := []byte(`{"type":"anomaly","data":{},"links":{"console":"https://app.costnative.com/insights","api":null}}`)
	event, err := VerifyWebhookAt(body, signedHeader(body), testWebhookSecret, signedAt)
	if err != nil {
		t.Fatal(err)
	}
	if event.Links.Console != "https://app.costnative.com/insights" || event.Links.API != nil || event.IsTest {
		t.Fatalf("links not read: %+v", event.Links)
	}
}

func TestVerifyWebhook_TheClock_IsNowByDefault(t *testing.T) {
	header := http.Header{}
	header.Set(WebhookIDHeader, "msg")
	header.Set(WebhookTimestampHeader, "1")
	header.Set(WebhookSignatureHeader, "v1,AAAA")
	_, err := VerifyWebhook([]byte("{}"), header, testWebhookSecret)
	var refused *WebhookVerificationError
	if !errors.As(err, &refused) || refused.Code != WebhookErrorTimestampOutOfTolerance {
		t.Fatalf("a 1970 timestamp verified against the real clock: %v", err)
	}
}

// signedAt is the moment signedHeader signs a body at.
var signedAt = time.Unix(1795000000, 0)

func signedHeader(body []byte) http.Header {
	key, err := webhookSigningKey(testWebhookSecret)
	if err != nil {
		panic(err)
	}
	const id = "msg"
	timestamp := strconv.FormatInt(signedAt.Unix(), 10)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + timestamp + "."))
	mac.Write(body)
	header := http.Header{}
	header.Set(WebhookIDHeader, id)
	header.Set(WebhookTimestampHeader, timestamp)
	header.Set(WebhookSignatureHeader, webhookSignatureV1+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	return header
}

func TestVerifyWebhook_AMalformedSignature_IsAMismatch(t *testing.T) {
	cases := map[string]http.Header{
		"a v1 entry that is not base64": {
			WebhookIDHeader:        {"msg"},
			WebhookTimestampHeader: {"100"},
			WebhookSignatureHeader: {"v1,!!!!"},
		},
	}
	for name, header := range cases {
		t.Run(name, func(t *testing.T) {
			canonical := http.Header{}
			for key, values := range header {
				canonical.Set(key, values[0])
			}
			_, err := VerifyWebhookAt([]byte("{}"), canonical, testWebhookSecret, time.Unix(100, 0))
			var refused *WebhookVerificationError
			if !errors.As(err, &refused) || refused.Code != WebhookErrorSignatureMismatch {
				t.Fatalf("want signature_mismatch, got %v", err)
			}
			if refused.Error() == "" {
				t.Fatal("no message")
			}
		})
	}
}
