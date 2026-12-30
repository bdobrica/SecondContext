"""Allow EPUB binary book uploads in knowledge_sources constraints."""

from alembic import op

revision = "0005_epub_format"
down_revision = "0004_derived_candidates"
branch_labels = None
depends_on = None


def upgrade():
    op.drop_constraint("ck_sources_format", "knowledge_sources", type_="check")
    op.create_check_constraint(
        "ck_sources_format",
        "knowledge_sources",
        "format IS NULL OR format IN ('html','pdf','docx','epub','markdown','json','yaml','text')",
    )
    op.drop_constraint("ck_sources_binary_input", "knowledge_sources", type_="check")
    op.create_check_constraint(
        "ck_sources_binary_input",
        "knowledge_sources",
        "input_bytes IS NULL OR (kind = 'file' AND format IS NOT NULL "
        "AND format IN ('pdf','docx','epub') "
        "AND input_text IS NULL)",
    )


def downgrade():
    op.drop_constraint("ck_sources_binary_input", "knowledge_sources", type_="check")
    op.create_check_constraint(
        "ck_sources_binary_input",
        "knowledge_sources",
        "input_bytes IS NULL OR (kind = 'file' AND format IS NOT NULL "
        "AND format IN ('pdf','docx') "
        "AND input_text IS NULL)",
    )
    op.drop_constraint("ck_sources_format", "knowledge_sources", type_="check")
    op.create_check_constraint(
        "ck_sources_format",
        "knowledge_sources",
        "format IS NULL OR format IN ('html','pdf','docx','markdown','json','yaml','text')",
    )
