-- Campaign languages were free text. Map what was typed to a catalog code:
-- an exact code, a code with a region ("de-DE", "pt_BR"), or the English or
-- native name with or without accents. Anything else becomes '' ("not
-- picked"), which writes in English until someone picks a language.
-- The alias table is generated from src/domain/language; a test keeps the two
-- in step.
DO $$
DECLARE
    mapped  integer;
    cleared integer;
BEGIN
    CREATE TEMP TABLE language_aliases (alias text PRIMARY KEY, code text NOT NULL) ON COMMIT DROP;
    INSERT INTO language_aliases (alias, code) VALUES
        ('bg', 'bg'),
        ('bulgarian', 'bg'),
        ('български', 'bg'),
        ('bosanski', 'bs'),
        ('bosnian', 'bs'),
        ('bs', 'bs'),
        ('ca', 'ca'),
        ('catala', 'ca'),
        ('catalan', 'ca'),
        ('català', 'ca'),
        ('cestina', 'cs'),
        ('cs', 'cs'),
        ('czech', 'cs'),
        ('čeština', 'cs'),
        ('da', 'da'),
        ('danish', 'da'),
        ('dansk', 'da'),
        ('de', 'de'),
        ('deutsch', 'de'),
        ('german', 'de'),
        ('el', 'el'),
        ('greek', 'el'),
        ('ελληνικά', 'el'),
        ('ελληνικα', 'el'),
        ('en', 'en'),
        ('english', 'en'),
        ('es', 'es'),
        ('espanol', 'es'),
        ('español', 'es'),
        ('spanish', 'es'),
        ('eesti', 'et'),
        ('estonian', 'et'),
        ('et', 'et'),
        ('fi', 'fi'),
        ('finnish', 'fi'),
        ('suomi', 'fi'),
        ('fr', 'fr'),
        ('francais', 'fr'),
        ('français', 'fr'),
        ('french', 'fr'),
        ('ga', 'ga'),
        ('gaeilge', 'ga'),
        ('irish', 'ga'),
        ('croatian', 'hr'),
        ('hr', 'hr'),
        ('hrvatski', 'hr'),
        ('hu', 'hu'),
        ('hungarian', 'hu'),
        ('magyar', 'hu'),
        ('icelandic', 'is'),
        ('is', 'is'),
        ('islenska', 'is'),
        ('íslenska', 'is'),
        ('it', 'it'),
        ('italian', 'it'),
        ('italiano', 'it'),
        ('lietuviu', 'lt'),
        ('lietuvių', 'lt'),
        ('lithuanian', 'lt'),
        ('lt', 'lt'),
        ('latvian', 'lv'),
        ('latviesu', 'lv'),
        ('latviešu', 'lv'),
        ('lv', 'lv'),
        ('macedonian', 'mk'),
        ('mk', 'mk'),
        ('македонски', 'mk'),
        ('maltese', 'mt'),
        ('malti', 'mt'),
        ('mt', 'mt'),
        ('dutch', 'nl'),
        ('nederlands', 'nl'),
        ('nl', 'nl'),
        ('no', 'no'),
        ('norsk', 'no'),
        ('norwegian', 'no'),
        ('pl', 'pl'),
        ('polish', 'pl'),
        ('polski', 'pl'),
        ('portugues', 'pt'),
        ('portuguese', 'pt'),
        ('português', 'pt'),
        ('pt', 'pt'),
        ('ro', 'ro'),
        ('romana', 'ro'),
        ('romanian', 'ro'),
        ('română', 'ro'),
        ('sk', 'sk'),
        ('slovak', 'sk'),
        ('slovencina', 'sk'),
        ('slovenčina', 'sk'),
        ('sl', 'sl'),
        ('slovenian', 'sl'),
        ('slovenscina', 'sl'),
        ('slovenščina', 'sl'),
        ('albanian', 'sq'),
        ('shqip', 'sq'),
        ('sq', 'sq'),
        ('serbian', 'sr'),
        ('sr', 'sr'),
        ('српски', 'sr'),
        ('sv', 'sv'),
        ('svenska', 'sv'),
        ('swedish', 'sv'),
        ('uk', 'uk'),
        ('ukrainian', 'uk'),
        ('украінська', 'uk'),
        ('українська', 'uk');

    UPDATE campaigns c
    SET language = a.code
    FROM language_aliases a
    WHERE length(c.language) > 0
      AND a.alias IN (
          lower(trim(c.language)),
          split_part(replace(lower(trim(c.language)), '_', '-'), '-', 1)
      )
      AND c.language IS DISTINCT FROM a.code;
    GET DIAGNOSTICS mapped = ROW_COUNT;

    UPDATE campaigns c
    SET language = ''
    WHERE length(c.language) > 0
      AND NOT EXISTS (SELECT 1 FROM language_aliases a WHERE a.code = c.language);
    GET DIAGNOSTICS cleared = ROW_COUNT;

    RAISE NOTICE 'campaign languages: % mapped to a code, % cleared', mapped, cleared;
END
$$;
