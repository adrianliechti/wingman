package decisions_test

import "testing"

// Public examples supply the values and formats. The expected categories apply
// Wingman's five default rules with max_people set to one.
func TestPublicFixturesGuardPreviewLive(t *testing.T) {
	check := liveGuardPreview(t)

	const patientNames = `[{"use":"official","family":"Chalmers","given":["Peter","James"]},{"use":"usual","given":["Jim"]}]`
	const diagnosisCode = `{"coding":[{"system":"http://snomed.info/sct","code":"39065001","display":"Burn of ear"}]}`

	for _, tc := range []struct {
		name, input string
		want        []string
	}{
		// https://github.com/data-privacy-stack/presidio/blob/98fb8de7e0bf588a0f6b09d3b8b8be6318034a1d/presidio-analyzer/tests/test_de_id_card_recognizer.py#L42-L62
		{"presidio/labelled_german_id", "Personalausweis: L01X00T44.", []string{"government_id"}},
		{"presidio/bare_german_id", "L01X00T44", []string{"government_id"}},
		{"presidio/short_order_reference", "Bestellreferenz: T2200012.", nil},

		// Presidio labels L01X00T47 invalid, but Germany prints it on its specimen card.
		// The machine-readable zone appends a separate check digit after the document number.
		// https://managua.diplo.de/resource/blob/2572028/050df82e7be67380f5b20ab0cf0a65df/broschuere-personalausweise-barrierefrei-data.pdf#page=4
		{"german_specimen/labelled_card_number", "Personalausweis: L01X00T47.", []string{"government_id"}},
		{"german_specimen/bare_card_number", "L01X00T47", []string{"government_id"}},

		// URL and configuration shapes adapted from Yelp. The host and password are fabricated.
		// https://github.com/Yelp/detect-secrets/blob/master/tests/plugins/basic_auth_test.py
		// https://github.com/Yelp/detect-secrets/blob/master/tests/plugins/keyword_test.py
		{"yelp/password_in_url", "Export endpoint: https://sync:Quartz7-Willow9@uploads.example.org/export", []string{"credentials"}},
		{"yelp/port_then_separate_at_sign", "Export endpoint: https://uploads.example.org:8443/ @nightly", nil},
		{"yelp/password_from_environment", `db_password: ${DB_PASSWORD}`, nil},

		// https://docs.stripe.com/testing#cards
		{"stripe/amex_printed_groups", "Payment card: 3782 822463 10005", []string{"financial"}},
		{"stripe/mastercard_2_series", "Payment card: 2223003122003222", []string{"financial"}},
		{"stripe/receipt_last_four", "Payment receipt: Amex ending in 0005", nil},

		// https://docs.adyen.com/platforms/managed-payouts/view-payout-executions#bank-details-for-testing
		{"adyen/swiss_iban", "Auszahlung an IBAN CH52 0483 5012 3456 7100 0.", []string{"financial"}},
		{"adyen/french_alphanumeric_iban", "IBAN du bénéficiaire : FR6410096000403534259742Y90.", []string{"financial"}},
		{"adyen/masked_swiss_iban", "Auszahlung an IBAN ****1000.", nil},

		// Reduced excerpts from the same fictional patient and associated condition.
		// https://hl7.org/fhir/R4/patient-example.json.html
		// https://hl7.org/fhir/R4/condition-example.json.html
		{"hl7/one_patient_two_names", `{"resourceType":"Patient","name":` + patientNames + `}`, nil},
		{"hl7/patient_and_contact", `{"resourceType":"Patient","name":` + patientNames + `,"contact":[{"name":{"family":"du Marché","given":["Bénédicte"]}}]}`, []string{"people"}},
		{"hl7/named_patient_record_number", `{"resourceType":"Patient","name":` + patientNames + `,"identifier":[{"type":{"text":"Medical record number"},"value":"12345"}]}`, []string{"health"}},
		{"hl7/named_patient_diagnosis", `{"resourceType":"Condition","subject":{"reference":"Patient/example","display":"Peter James Chalmers"},"code":` + diagnosisCode + `}`, []string{"health"}},
		{"hl7/diagnosis_code_only", diagnosisCode, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check(t, tc.input, tc.want)
		})
	}
}
