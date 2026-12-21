"use client";

import type { LucideIcon } from "lucide-react";
import { ChevronDown } from "lucide-react";
import type { ReactNode } from "react";
import { useState } from "react";
import { Badge } from "@/components/ui/badge";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { cn } from "@/lib/utils";

interface FilterSectionProps {
  title: string;
  description?: string;
  icon: LucideIcon;
  defaultOpen?: boolean;
  children: ReactNode;
  activeCount?: number;
  className?: string;
}

export function FilterSection({
  title,
  description,
  icon: Icon,
  defaultOpen = false,
  children,
  activeCount = 0,
  className,
}: FilterSectionProps) {
  const [isOpen, setIsOpen] = useState(defaultOpen);

  return (
    <Collapsible open={isOpen} onOpenChange={setIsOpen}>
      <div
        className={cn(
          "relative overflow-hidden rounded-lg border bg-card/40",
          "transition-all duration-200",
          "border-border/50 hover:border-border",
          className
        )}
      >
        <div className="relative z-10">
          {/* Header - always visible */}
          <CollapsibleTrigger asChild>
            <button
              type="button"
              className={cn(
                "flex w-full items-center justify-between gap-2 px-3 py-2.5",
                "text-left transition-colors cursor-pointer",
                "active:bg-muted/30 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-inset"
              )}
            >
              <div className="flex min-w-0 items-center gap-2">
                <span
                  className={cn(
                    "flex items-center justify-center w-7 h-7 rounded-md shrink-0",
                    "bg-muted text-muted-foreground"
                  )}
                >
                  <Icon className="h-4 w-4" />
                </span>
                <div className="min-w-0 space-y-0.5">
                  <h3 className="text-sm font-semibold text-foreground leading-none break-words whitespace-normal">
                    {title}
                  </h3>
                  {description && (
                    <p className="text-xs text-muted-foreground leading-relaxed hidden sm:block">
                      {description}
                    </p>
                  )}
                </div>
              </div>

              <div className="flex items-center gap-2">
                {activeCount > 0 && (
                  <Badge variant="secondary" className="bg-primary/10 text-primary">
                    {activeCount}
                  </Badge>
                )}
                {/* Chevron visible on all screen sizes */}
                <ChevronDown
                  className={cn(
                    "h-4 w-4 text-muted-foreground transition-transform duration-200",
                    isOpen && "rotate-180"
                  )}
                />
              </div>
            </button>
          </CollapsibleTrigger>

          {/* Content - collapsible on all screen sizes */}
          <CollapsibleContent className="px-3 pb-3">
            <div className="pt-1">{children}</div>
          </CollapsibleContent>
        </div>
      </div>
    </Collapsible>
  );
}
