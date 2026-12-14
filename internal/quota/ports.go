// Package quota lê a cota real de cada chave na API de uso do provedor
// (RF-14) e mantém a última leitura em memória (domain.QuotaView).
//
// O pacote vive FORA do domain (que continua PURO): declara portas mínimas
// consumer-side (subconjuntos dos repositórios postgres), recebe o leitor
// HTTP (domain.QuotaReader, implementado por internal/adapters/providerquota)
// e orquestra: carregar chave → carregar provedor → há leitor? → decifrar →
// ler com timeout → carimbar a fotografia → guardar → métrica.
//
// Segurança: a chave decifrada vive só durante a chamada e é zeroizada em
// seguida; nunca é logada (o logger injetado passa pelo SanitizingHandler do
// main; este pacote nunca usa slog.Default()). Logs levam apenas key_id, host,
// tipo de erro e duração — nunca a mensagem do provedor.
package quota

import (
	"context"

	"github.com/hacklabr/ai-pool/internal/domain"
)

// KeySource carrega chaves (com o ciphertext) da organização. Satisfeita por
// postgres.KeyRepo (GetByID, ListAll).
type KeySource interface {
	GetByID(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID) (*domain.ProviderKey, error)
	ListAll(ctx context.Context, orgID domain.OrganizationID) ([]domain.ProviderKey, error)
}

// ProviderSource carrega o provedor (endereço-base) de uma chave. Satisfeita
// por postgres.ProviderRepo.GetByID.
type ProviderSource interface {
	GetByID(ctx context.Context, orgID domain.OrganizationID, providerID domain.ID) (*domain.Provider, error)
}
