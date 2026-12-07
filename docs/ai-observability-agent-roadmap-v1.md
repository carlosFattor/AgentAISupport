# AI Observability Agent

## Roadmap de desenvolvimento da V1

**Versão:** 1.0\
**Data:** 04/12/2026\
**Status:** Planejamento

------------------------------------------------------------------------

## 1. Objetivo

Este documento consolida o roadmap de desenvolvimento da primeira versão
(V1) do AI Observability Agent. O objetivo é orientar a implementação
incremental, priorizando a validação das principais dependências
técnicas antes da construção completa da solução.

O AI Observability Agent será uma plataforma interna de investigação de
problemas em aplicações monitoradas por Dynatrace e Grafana. O agente
deverá coletar e correlacionar evidências, formular hipóteses de causa
raiz e apresentar recomendações fundamentadas.

A V1 terá autonomia limitada a diagnóstico e recomendações. O sistema
não executará correções ou alterações nos ambientes monitorados.

## 2. Escopo e decisões arquiteturais consolidadas

  Área                            Decisão para a V1
  ------------------------------- ----------------------------------------------------
  Organização                     Uma organização, múltiplos usuários
  Interface                       OpenBot como aplicativo local dos usuários
  Comunicação                     MCP remoto via Streamable HTTP sobre HTTPS
  Backend                         Go com Gin
  Framework de agentes            Eino
  Arquitetura                     Monólito modular
  Processamento                   Worker assíncrono
  Fila inicial                    PostgreSQL
  Persistência                    PostgreSQL
  Identidade                      Google OpenID Connect (OIDC)
  Proteção do MCP                 OAuth próprio, com tokens emitidos pela plataforma
  Autorização                     RBAC com papéis ADMIN e USER
  Integrações                     Dynatrace e Grafana
  Observabilidade da plataforma   OpenTelemetry e Grafana
  Logging                         `log/slog`
  Ações do agente                 Somente leitura, diagnóstico e recomendações

### 2.1 Itens fora do escopo inicial

Os itens abaixo poderão ser avaliados em versões futuras, mas não são
pré-requisitos da V1:

-   Frontend web próprio.
-   Kafka.
-   Redis.
-   Kubernetes.
-   RAG e pgvector.
-   Arquitetura multiagente.
-   Integrações com Slack ou Microsoft Teams.
-   Execução automática de correções.
-   Multi-tenancy e múltiplas organizações.

### 2.2 Arquitetura lógica

O OpenBot será executado localmente nos computadores dos usuários e se
conectará ao servidor MCP remoto do AI Observability Agent.

O backend será hospedado em VPS ou cloud e conterá:

-   MCP Server: exposição das ferramentas utilizadas pelo OpenBot.
-   Application Services: regras de negócio compartilhadas pelas
    interfaces.
-   Eino: raciocínio e orquestração do processo de investigação.
-   Worker: execução assíncrona das investigações.
-   Connectors: integração read-only com Dynatrace e Grafana.
-   PostgreSQL: persistência de usuários, configurações, investigações,
    evidências, relatórios e jobs.

O MCP Server não deverá executar investigações longas dentro da
requisição. A ferramenta `start_investigation` deverá registrar a
investigação e o job de forma transacional e retornar rapidamente um
identificador e o estado inicial.

## 3. Roadmap de implementação

A execução está dividida em seis etapas. A ordem prioriza a redução de
riscos técnicos e a validação das dependências externas.

### Etapa 1 --- Prova de conceito OpenBot + MCP + autenticação

**Prioridade: crítica**

**Objetivo:** comprovar que o OpenBot consegue consumir o servidor MCP
remoto e que cada usuário consegue autenticar-se individualmente.

Atividades:

1.  Criar um MCP Server mínimo em Go.
2.  Publicar o servidor em ambiente remoto de teste com HTTPS.
3.  Configurar o OpenBot para conectar ao endpoint MCP remoto.
4.  Implementar uma ferramenta simples de teste, por exemplo `whoami` ou
    `list_applications`.
5.  Implementar ou validar o fluxo OAuth necessário para proteger o MCP.
6.  Integrar o Google como Identity Provider usando OIDC.
7.  Validar o fluxo com pelo menos dois usuários distintos.
8.  Verificar que tokens e permissões não são compartilhados entre
    usuários.
9.  Testar expiração, renovação e falha de autenticação.
10. Documentar as limitações e os requisitos de configuração do OpenBot.

**Critérios de aceite:**

-   O OpenBot conecta-se ao MCP remoto por HTTPS.
-   A ferramenta de teste pode ser descoberta e executada.
-   Dois usuários conseguem autenticar-se com identidades independentes.
-   O backend identifica corretamente o usuário em cada chamada.
-   Um usuário não consegue utilizar a identidade ou os tokens do outro.
-   Tokens expirados ou inválidos são rejeitados.
-   A configuração necessária para adicionar novos usuários está
    documentada.

**Risco a resolver:** confirmar como a versão escolhida do OpenBot
gerencia a configuração MCP e a autenticação OAuth por usuário,
especialmente em ambientes compartilhados.

**Entregáveis:**

-   Repositório ou módulo inicial do MCP Server.
-   Configuração de conexão do OpenBot.
-   Fluxo de autenticação funcional em ambiente de teste.
-   Relatório dos resultados da POC e das limitações encontradas.

**Gate de decisão:** não avançar para a implementação completa da
plataforma até comprovar a autenticação individual e a integração MCP.

### Etapa 2 --- Fundação do backend

**Prioridade: alta**

**Objetivo:** construir a base estrutural, de segurança e processamento
da aplicação.

Atividades:

1.  Criar a estrutura do monólito modular em Go.
2.  Configurar Gin e os endpoints operacionais necessários.
3.  Definir módulos de domínio e limites entre camadas.
4.  Configurar PostgreSQL.
5.  Implementar migrations, índices e constraints iniciais.
6.  Implementar Google OIDC com Authorization Code Flow e PKCE.
7.  Implementar OAuth próprio para proteger o MCP.
8.  Implementar emissão e validação de access tokens de curta duração.
9.  Implementar refresh tokens com rotação e armazenamento de hashes.
10. Implementar provisionamento automático de usuários autenticados pelo
    Google.
11. Implementar RBAC com `ADMIN` e `USER`.
12. Implementar auditoria das operações relevantes.
13. Implementar fila de jobs no PostgreSQL.
14. Implementar worker com aquisição concorrente de jobs, lease, retry e
    backoff.
15. Configurar testes unitários e de integração.

**Diretrizes de autenticação e autorização:**

-   Google será o Identity Provider.
-   A identidade externa será identificada por `provider + sub`; e-mail
    será atributo, não chave de identidade.
-   O domínio do e-mail não será restringido na V1.
-   O backend emitirá seus próprios tokens para acesso ao MCP.
-   O token Google não será utilizado diretamente como token MCP.
-   Usuários novos receberão papel padrão `USER`.
-   O papel `ADMIN` será provisionado por configuração segura, não
    automaticamente para o primeiro usuário.
-   O backend deverá verificar se o usuário continua ativo.
-   A autorização deverá considerar o papel e a propriedade/acesso à
    investigação.

**Simplificações de V1 para tokens:**

Não implementar `revoked_at`, `last_used_at`, identificadores extras de
sessão ou histórico detalhado de renovação. A invalidação poderá ocorrer
por exclusão ou invalidação dos registros correspondentes, mantendo
expiração, rotação de refresh tokens e armazenamento de hashes.

**Critérios de aceite:**

-   Aplicação inicia e executa migrations em ambiente limpo.
-   Login Google funciona.
-   Tokens MCP são emitidos, validados e renovados.
-   Usuários inativos não conseguem acessar as ferramentas.
-   Papéis ADMIN e USER são aplicados.
-   Operações relevantes são auditadas.
-   Jobs são persistidos e processados pelo worker.
-   Falhas recuperáveis podem ser tentadas novamente sem duplicar
    indevidamente o processamento.

**Entregáveis:**

-   Estrutura do projeto Go.
-   Modelo de dados e migrations.
-   Autenticação e autorização.
-   MCP Server integrado aos Application Services.
-   Worker e fila PostgreSQL.
-   Testes automatizados da fundação.

### Etapa 3 --- Integrações de observabilidade

**Prioridade: alta**

**Objetivo:** permitir a coleta confiável de dados de telemetria das
plataformas monitoradas.

#### Dynatrace

Atividades:

-   Definir o mecanismo de autenticação por API Token.
-   Definir permissões mínimas read-only.
-   Implementar acesso às APIs necessárias.
-   Avaliar consultas DQL e APIs de métricas, logs e traces.
-   Definir limites de tempo, paginação e limites de volume.
-   Implementar tratamento de erros, timeout e retry.

#### Grafana

Atividades:

-   Definir autenticação por Service Account Token.
-   Configurar permissões read-only.
-   Identificar os data sources disponíveis.
-   Implementar consultas PromQL para métricas.
-   Implementar consultas LogQL quando Loki estiver disponível.
-   Avaliar acesso a traces conforme o data source utilizado.
-   Definir limites de tempo, paginação e volume de dados.
-   Implementar tratamento de erros, timeout e retry.

#### Catálogo e normalização

Também será necessário:

-   Implementar cadastro de aplicações.
-   Associar aplicações aos ambientes, serviços e integrações.
-   Definir como identificar serviços e dependências.
-   Normalizar os resultados dos conectores em um formato comum de
    evidência.
-   Registrar origem, consulta, intervalo temporal e horário de coleta.
-   Tratar indisponibilidade parcial de uma das plataformas.

**Critérios de aceite:**

-   Conectores consultam as plataformas usando credenciais read-only.
-   Consultas respeitam timeout e limites configurados.
-   Falhas de integração são registradas e retornadas de forma
    controlada.
-   Evidências mantêm origem e contexto suficientes para auditoria.
-   O sistema consegue operar com apenas uma das plataformas disponível,
    indicando limitações no resultado.

**Entregáveis:**

-   Connector Dynatrace.
-   Connector Grafana.
-   Modelo normalizado de evidências.
-   Cadastro de aplicações e integrações.
-   Testes de contrato e integração.

### Etapa 4 --- Agente de investigação com Eino

**Prioridade: alta**

**Objetivo:** implementar o fluxo de raciocínio que transforma
solicitações e dados de telemetria em diagnósticos rastreáveis.

Fluxo proposto:

1.  Identificação da aplicação, ambiente e serviços envolvidos.
2.  Definição ou confirmação da janela temporal.
3.  Coleta de métricas, logs e traces disponíveis.
4.  Normalização e organização das evidências.
5.  Identificação de anomalias e relações temporais.
6.  Formulação de hipóteses.
7.  Avaliação das hipóteses em relação às evidências.
8.  Produção do diagnóstico, nível de confiança e recomendações.
9.  Persistência do relatório e dos elementos que sustentam suas
    conclusões.

Atividades:

-   Definir os estados da investigação.
-   Definir os dados obrigatórios para iniciar uma investigação.
-   Definir como identificar aplicação e ambiente a partir da
    solicitação.
-   Implementar o workflow Eino.
-   Definir limites de chamadas ao LLM, tokens e duração.
-   Implementar tratamento de evidências insuficientes ou conflitantes.
-   Registrar etapas, ferramentas utilizadas e resultados.
-   Diferenciar fatos observados, hipóteses e recomendações.
-   Evitar conclusões sem evidências associadas.

**Critérios de aceite:**

-   Uma investigação percorre o fluxo definido e termina em estado
    consistente.
-   As conclusões relevantes apontam para evidências armazenadas.
-   O relatório distingue evidência, hipótese, diagnóstico e
    recomendação.
-   O sistema informa quando os dados são insuficientes.
-   Limites de tempo e consumo de LLM são respeitados.
-   Nenhuma ferramenta executa alterações nos ambientes monitorados.

**Entregáveis:**

-   Workflow Eino.
-   Contratos internos de investigação.
-   Modelo de findings e recomendações.
-   Persistência das etapas e evidências.
-   Relatório estruturado.
-   Testes com cenários de falha e dados insuficientes.

### Etapa 5 --- Integração completa com OpenBot

**Prioridade: alta**

**Objetivo:** disponibilizar o fluxo de investigação completo pela
interface conversacional.

Ferramentas MCP iniciais:

  -----------------------------------------------------------------------
  Ferramenta                          Responsabilidade
  ----------------------------------- -----------------------------------
  `list_applications`                 Listar aplicações disponíveis ao
                                      usuário

  `get_application_health`            Consultar a condição geral de uma
                                      aplicação

  `start_investigation`               Registrar e iniciar uma
                                      investigação assíncrona

  `get_investigation_status`          Consultar estado e progresso

  `get_investigation_report`          Consultar o relatório final

  `list_investigations`               Listar investigações acessíveis ao
                                      usuário
  -----------------------------------------------------------------------

Ferramentas posteriores, se necessárias:

-   `get_application_metrics`
-   `get_investigation_evidence`

Atividades:

-   Finalizar schemas de entrada e saída das ferramentas MCP.
-   Padronizar erros e mensagens de validação.
-   Implementar paginação e filtros nas listagens.
-   Aplicar autorização em todas as ferramentas.
-   Garantir que `start_investigation` retorne rapidamente com
    identificador e estado inicial.
-   Persistir investigação e job na mesma transação.
-   Implementar consulta de status e relatório.
-   Testar o fluxo completo no OpenBot com múltiplos usuários.

**Critérios de aceite:**

-   O usuário consegue listar aplicações e iniciar uma investigação pelo
    OpenBot.
-   A chamada inicial retorna sem aguardar o processamento longo.
-   O usuário consegue acompanhar o status.
-   O relatório final é apresentado com evidências e recomendações.
-   O usuário não acessa investigações sem autorização.
-   Falhas e estados intermediários são apresentados de maneira
    compreensível.

**Entregáveis:**

-   Ferramentas MCP definitivas da V1.
-   Schemas e contratos documentados.
-   Testes ponta a ponta OpenBot → MCP → Worker → conectores →
    relatório.
-   Guia de configuração do OpenBot para os usuários.

### Etapa 6 --- Preparação para produção

**Prioridade: alta antes da liberação**

**Objetivo:** garantir segurança, estabilidade, capacidade operacional e
recuperação.

Atividades:

-   Escolher VPS ou cloud gerenciada.
-   Definir imagens Docker e estratégia de deploy.
-   Configurar PostgreSQL, backups e testes de restauração.
-   Definir armazenamento seguro de secrets.
-   Configurar conectividade segura com Dynatrace e Grafana.
-   Configurar OpenTelemetry para traces, métricas e logs.
-   Criar dashboards e alertas operacionais.
-   Padronizar correlação por usuário, job e investigação.
-   Definir limites de consumo e orçamento de LLM.
-   Executar testes de carga e concorrência.
-   Executar revisão de segurança e dependências.
-   Definir retenção de investigações e evidências.
-   Documentar deploy, rollback e recuperação de falhas.

**Critérios de aceite:**

-   Deploy pode ser executado de forma repetível.
-   Backup e restauração do PostgreSQL foram testados.
-   Secrets não são armazenados em código ou imagens.
-   Métricas, logs e traces permitem investigar falhas da própria
    plataforma.
-   Limites de concorrência e consumo estão configurados.
-   Testes de segurança e carga não apresentam bloqueadores conhecidos.
-   Procedimentos operacionais estão documentados.

**Entregáveis:**

-   Infraestrutura da V1.
-   Pipeline de CI/CD.
-   Dashboards e alertas.
-   Procedimentos de backup, restore e rollback.
-   Relatório de testes e revisão de segurança.
-   Runbook operacional.

## 4. Modelo de dados inicial

O modelo deverá contemplar, no mínimo, os seguintes grupos de entidades.

### Identidade e segurança

-   `users`
-   `user_identities`
-   `user_roles`
-   `oauth_clients`
-   `oauth_authorizations`
-   `oauth_tokens`
-   `audit_logs`

### Domínio de observabilidade

-   `applications`
-   `integrations`

### Investigação

-   `investigations`
-   `investigation_jobs`
-   `investigation_steps`
-   `tool_executions`
-   `evidence`
-   `findings`
-   `recommendations`

A investigação deverá registrar o usuário que a criou (`created_by`). As
consultas e operações devem respeitar as regras de autorização. Não
haverá entidades de organização, membros de organização ou `tenant_id`
na V1.

## 5. Requisitos transversais

### Segurança

-   Acesso às integrações de observabilidade somente leitura.
-   Segredos armazenados em mecanismo apropriado, nunca em texto puro no
    banco ou nos logs.
-   Tokens armazenados como hashes quando aplicável.
-   Validação de issuer, audience, assinatura e expiração dos tokens.
-   Autorização aplicada no servidor, não apenas na interface.
-   Auditoria de ações administrativas e de investigação.
-   Proteção contra acesso indevido a relatórios e evidências.

### Resiliência

-   Timeouts explícitos para chamadas externas.
-   Retry com backoff para falhas transitórias.
-   Idempotência no processamento dos jobs.
-   Recuperação de jobs abandonados por lease.
-   Limites de concorrência.
-   Tratamento de indisponibilidade parcial das integrações.
-   Estados de erro claros e persistidos.

### Observabilidade

-   Instrumentação OpenTelemetry no MCP Server, Application Services,
    worker e conectores.
-   Logs estruturados com `log/slog`.
-   Correlação por request, job e investigation ID.
-   Dashboards de latência, falhas, filas, duração de investigações e
    consumo de LLM.
-   Não registrar tokens, secrets ou dados sensíveis desnecessários.

### Controle de custos

-   Limites de tokens por investigação.
-   Limites de chamadas ao LLM.
-   Timeout e limite de duração de investigação.
-   Limites de concorrência.
-   Registro do consumo por investigação e usuário, conforme necessidade
    operacional.

## 6. Riscos e decisões que ainda precisam ser fechadas

  -----------------------------------------------------------------------
  Risco ou pendência      Ação recomendada        Etapa
  ----------------------- ----------------------- -----------------------
  OAuth MCP no OpenBot    Validar autenticação    1
                          individual por usuário  

  Compartilhamento da     Testar configuração e   1
  configuração MCP        distribuição entre      
                          usuários                

  Licença OpenBot         Revisar termos PolyForm 1
                          Noncommercial e         
                          confirmar permissão     
                          para uso pretendido     

  Acesso ao Grafana       Identificar data        3
                          sources, rede e         
                          permissões disponíveis  

  Cobertura das APIs      Selecionar APIs e       3
  Dynatrace               consultas necessárias
                          Opção: SDK Go do
                          dtctl, ver pesquisa
                          em docs/research-
                          dynatrace-for-ai.md

  Correlação de           Definir estratégia para 3 e 4
  telemetria              relacionar serviços,    
                          logs, métricas e traces 

  Qualidade dos           Criar cenários de       4
  diagnósticos            validação e critérios   
                          de evidência            

  Retenção de dados       Definir prazos para     2 e 6
                          investigações,          
                          evidências e auditoria  

  Infraestrutura final    Escolher VPS ou cloud   6
                          gerenciada e            
                          dimensionamento         
  -----------------------------------------------------------------------

## 7. Sequência recomendada e gates

A sequência recomendada é:

1.  **POC OpenBot + MCP + Google OIDC/OAuth.**
2.  Fundação do backend, autenticação, autorização e worker.
3.  Integrações Dynatrace e Grafana.
4.  Workflow de investigação com Eino.
5.  Ferramentas MCP e integração ponta a ponta.
6.  Preparação e liberação para produção.

Cada etapa deve terminar com seus critérios de aceite verificados. A
Etapa 1 é um gate obrigatório: se a autenticação individual ou a
integração MCP não funcionar conforme esperado, a arquitetura de acesso
deverá ser revisada antes de ampliar o investimento na implementação.

## 8. Definição de pronto da V1

A V1 poderá ser considerada pronta quando:

-   Usuários conseguirem acessar o agente pelo OpenBot.
-   Cada usuário autenticar-se individualmente.
-   O backend aplicar RBAC e autorização por investigação.
-   Aplicações e integrações puderem ser cadastradas e consultadas.
-   Dynatrace e Grafana forem consultados com permissões read-only.
-   Investigações forem executadas assincronamente.
-   O agente produzir relatórios com evidências, hipóteses, diagnóstico
    e recomendações.
-   O usuário conseguir acompanhar o processamento e consultar o
    histórico autorizado.
-   A plataforma possuir logs, métricas e traces operacionais.
-   Backups, restauração, deploy e rollback estiverem documentados e
    testados.
-   A licença e as condições de uso do OpenBot estiverem verificadas
    para o contexto de implantação.

------------------------------------------------------------------------

**Observação:** este roadmap representa o planejamento técnico da V1 com
base nas decisões atuais. Prazos, estimativas de esforço, responsáveis e
dimensionamento de infraestrutura deverão ser definidos após a POC e a
decomposição das atividades em histórias de implementação.
