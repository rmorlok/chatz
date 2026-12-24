-- Resource kinds are registered by the application. Store the full ID under
-- bytewise collation so a change in case cannot alias a different resource.
CREATE DOMAIN public.resource_id AS text COLLATE "C"
    CHECK (VALUE ~ '^[a-z]+_[0-9A-Za-z]{16}$');
